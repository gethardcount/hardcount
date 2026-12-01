"""Ask Hardcount, before each LiteLLM call, whether to serve the customer.

Copy this file next to your LiteLLM config and add it to the callbacks:

    litellm_settings:
      callbacks: ["hardcount", "hardcount_litellm.gate"]

Settings, from the environment:

    HARDCOUNT_URL                  your Hardcount address
    HARDCOUNT_INGEST_KEY           a usage-only key (hc_ingest_...)
    HARDCOUNT_ON_ERROR             serve (default) or refuse: what a call gets
                                   when Hardcount cannot answer and no recent
                                   answer is held
    HARDCOUNT_UNKNOWN_CUSTOMER     refuse (default) or serve: a call with no
                                   customer, or one Hardcount does not know
    HARDCOUNT_LAST_ANSWER_SECONDS  how old the last answer may be when
                                   Hardcount cannot answer (default 300)

Tested with LiteLLM 1.83.9. How it behaves, and what it does not see:
https://gethardcount.com/docs/integrations/litellm/
"""
import asyncio
import logging
import os
import time

import httpx
from fastapi import HTTPException
from litellm.integrations.custom_logger import CustomLogger

log = logging.getLogger("hardcount")
log.setLevel(logging.INFO)

# An ask takes Hardcount at most 2 seconds.
TIMEOUT = httpx.Timeout(4.0)

# A refusal is a 402 or a 403. LiteLLM answers those at once; a 429 or a 5xx it would
# send again.
REFUSED = {
    "credit_used_up": (402, "Your prepaid credit is used up. Top up to continue."),
    "no_subscription": (403, "This customer has no active subscription."),
    "archived_customer": (403, "This customer is archived."),
    "unknown_customer": (403, "This customer is not known."),
    "no_customer": (403, "This call names no customer."),
}
UNAVAILABLE = (503, "The customer's credit could not be checked. Try again.")
MISCONFIGURED = (503, "The credit check is not set up correctly.")

# The calls that read or end what a customer already has, and tool calls. A
# refused customer may still make them. Every other call is asked about, one of a
# later LiteLLM included.
NOT_ASKED = frozenset("""
    acancel_batch acancel_eval acancel_fine_tuning_job acancel_interaction acancel_responses acancel_run
    adelete_container adelete_eval adelete_interaction adelete_responses adelete_run adelete_skill
    afile_content afile_delete afile_retrieve aget_eval aget_interaction aget_responses aget_run aget_skill
    alist_batches alist_containers alist_evals alist_fine_tuning_jobs alist_input_items alist_runs alist_skills
    aretrieve_batch aretrieve_container aretrieve_fine_tuning_job retrieve_batch
    avector_store_delete avector_store_file_content avector_store_file_delete avector_store_file_list
    avector_store_file_retrieve avector_store_list avector_store_retrieve
    avideo_content avideo_get_character avideo_list avideo_status
    call_mcp_tool list_mcp_tools
""".split())

GENERATE_CONTENT = ("agenerate_content", "agenerate_content_stream")


class Misconfigured(Exception):
    """Hardcount refuses the question itself: every ask would be answered so."""


class Gate(CustomLogger):
    def __init__(self, url, key, on_error="serve", unknown="refuse", last_answer_seconds=300.0, transport=None):
        super().__init__()
        for name, value in (("HARDCOUNT_URL", url), ("HARDCOUNT_INGEST_KEY", key)):
            if not value:
                raise Misconfigured(name + " is not set")
        for name, value in (("HARDCOUNT_ON_ERROR", on_error), ("HARDCOUNT_UNKNOWN_CUSTOMER", unknown)):
            if value not in ("serve", "refuse"):
                raise Misconfigured("%s is %r; set it to serve or refuse" % (name, value))
        self.url = url.rstrip("/") + "/v1/gate"
        self.headers = {"Authorization": "Bearer " + key}
        self.on_error, self.unknown = on_error, unknown
        self.last_answer_seconds = float(last_answer_seconds)
        self.transport = transport
        self.answers = {}  # customer: (answer, when it came)
        self.asking = {}  # customer: the ask in flight
        self.failed = {}  # customer: (the last ask's error, when)
        self.client = None

    def check(self):
        """Ask once, about no customer: stop the proxy when the URL or the key is wrong."""
        try:
            with httpx.Client(timeout=TIMEOUT) as client:
                answer = self.read(client.get(self.url, headers=self.headers))
        except Misconfigured:
            raise
        except Exception as err:
            log.warning("hardcount: no answer from %s at start (%s); calls follow HARDCOUNT_ON_ERROR until there is one", self.url, err)
            return
        if answer.get("reason") != "no_customer":
            raise Misconfigured("%s did not answer as Hardcount's gate: %s" % (self.url, answer))
        log.info("hardcount: the gate answers at %s", self.url)

    @staticmethod
    def read(response):
        """The answer. A 4xx other than 429 is the same on every ask: never a reason to serve."""
        if response.status_code == 200:
            answer = response.json()
            if not isinstance(answer, dict) or not isinstance(answer.get("serve"), bool):
                raise Misconfigured("an answer with no serve: %.200s" % response.text)
            return answer
        if 400 <= response.status_code < 500 and response.status_code != 429:
            raise Misconfigured("HTTP %d: %.200s" % (response.status_code, response.text))
        raise httpx.HTTPError("HTTP %d: %.200s" % (response.status_code, response.text))

    async def ask(self, customer):
        if self.client is None:
            self.client = httpx.AsyncClient(timeout=TIMEOUT, transport=self.transport)
        try:
            answer = self.read(await self.client.get(self.url, headers=self.headers, params={"external_customer_id": customer}))
        except Exception as err:
            self.failed[customer] = (err, time.monotonic())
            raise
        self.failed.pop(customer, None)
        self.answers[customer] = (answer, time.monotonic())
        return answer

    async def answer(self, customer):
        """The held answer while it is fresh, or the one ask in flight for the customer.
        An ask that failed is not made again for a second."""
        held = self.answers.get(customer)
        if held and time.monotonic() - held[1] < held[0].get("ask_again_seconds", 1):
            return held[0]
        try:
            failed = self.failed.get(customer)
            if failed and time.monotonic() - failed[1] < 1:
                raise failed[0].with_traceback(None)
            task = self.asking.get(customer)
            if task is None:
                self.forget()
                task = asyncio.ensure_future(self.ask(customer))
                self.asking[customer] = task
                task.add_done_callback(lambda done: (self.asking.pop(customer, None), done.cancelled() or done.exception()))
            return await asyncio.shield(task)
        except Misconfigured:
            raise
        except Exception as err:
            held = self.answers.get(customer)
            if held and time.monotonic() - held[1] < self.last_answer_seconds:
                return held[0]
            log.warning("hardcount: no answer for %r (%s): %s", customer, err, self.on_error)
            return None

    def forget(self):
        """Drop what is too old to be used, when much is held."""
        if len(self.answers) + len(self.failed) < 10000:
            return
        now = time.monotonic()
        self.answers = {c: a for c, a in self.answers.items() if now - a[1] < self.last_answer_seconds}
        self.failed = {c: f for c, f in self.failed.items() if now - f[1] < 1}

    async def decide(self, customer):
        """Returns when the customer may be served, and raises the refusal otherwise."""
        try:
            answer = await self.answer(customer or "")
        except Misconfigured as err:
            log.error("hardcount: refusing every call: %s", err)
            raise refusal(MISCONFIGURED)
        if answer is None:
            if self.on_error == "refuse":
                raise refusal(UNAVAILABLE)
            return
        if answer["serve"] or (self.unknown == "serve" and answer.get("reason") in ("unknown_customer", "no_customer")):
            return
        raise refusal(REFUSED.get(answer.get("reason"), (403, "This customer is not served.")))

    # LiteLLM looks for this on the class itself, so it is never inherited.
    async def async_pre_call_hook(self, user_api_key_dict, cache, data, call_type):
        # end_user_id is the customer the spend record names, whatever the body
        # or a header says: LiteLLM has already chosen between them.
        if getattr(call_type, "value", call_type) not in NOT_ASKED:
            await self.decide(getattr(user_api_key_dict, "end_user_id", None))
        return data

    # The native generateContent routes are asked about here. With a fallback
    # configured the check runs once for each deployment tried.
    async def async_pre_call_deployment_hook(self, kwargs, call_type):
        if getattr(call_type, "value", call_type) in GENERATE_CONTENT:
            try:
                await self.decide((kwargs.get("metadata") or {}).get("user_api_key_end_user_id"))
            except HTTPException as err:
                # LiteLLM sends a 5xx from here again and again, and each time asks
                # Hardcount, which is down. It answers a 424 at once.
                raise err if err.status_code < 500 else refusal((424, err.detail))


def refusal(what):
    return HTTPException(status_code=what[0], detail=what[1])


def from_environment():
    gate = Gate(
        os.environ.get("HARDCOUNT_URL"),
        os.environ.get("HARDCOUNT_INGEST_KEY"),
        os.environ.get("HARDCOUNT_ON_ERROR", "serve"),
        os.environ.get("HARDCOUNT_UNKNOWN_CUSTOMER", "refuse"),
        os.environ.get("HARDCOUNT_LAST_ANSWER_SECONDS", "300"),
    )
    gate.check()
    return gate


def __getattr__(name):
    """gate is made when LiteLLM loads it, so a test can import this file without settings."""
    if name == "gate":
        globals()["gate"] = made = from_environment()
        return made
    raise AttributeError(name)
