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
    HARDCOUNT_TOP_UP_URL           the page the refusal at zero credit tells the
                                   customer to top up at, such as your billing
                                   page (default none)

Tested with LiteLLM 1.112.0, and with 1.83.9, 1.111.0 and 1.113.4. How it behaves, and what it does not see:
https://gethardcount.com/docs/guides/litellm/
"""
import asyncio
import collections
import contextlib
import logging
import os
import re
import time

import httpx
from fastapi import HTTPException
from litellm.integrations.custom_logger import CustomLogger

log = logging.getLogger("hardcount")

# An ask takes Hardcount at most 2 seconds.
TIMEOUT = 4.0

# How many customers' answers one proxy worker holds. The oldest goes first.
HELD = 50000

# The longest external ID a customer of Hardcount can have, in characters.
MAX_ID_LENGTH = 255

# A refusal is a 402 or a 403. LiteLLM answers those at once; a 429 or a 5xx it would
# send again.
REFUSED = {
    "credit_used_up": (402, "Your prepaid credit is used up. Top up to continue."),
    "no_plan": (403, "This customer has no plan."),
    "archived_customer": (403, "This customer is archived."),
    "unknown_customer": (403, "This customer is not known."),
    "no_customer": (403, "This call names no customer."),
}
# The refusal at zero credit when HARDCOUNT_TOP_UP_URL is set.
CREDIT_USED_UP_AT = "Your prepaid credit is used up. Top up at %s."
# An http or https address: a host, then any path, query or fragment, in the characters a URL holds.
TOP_UP_URL = re.compile(r"https?://[A-Za-z0-9.-]+(:[0-9]+)?([/?#][A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]*)?")
UNAVAILABLE = (503, "The customer's credit could not be checked. Try again.")
MISCONFIGURED = (503, "The credit check is not set up correctly.")
FAILED = (503, "The credit check failed.")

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

# The calls that reach a provider with no pre-call hook: generateContent, and the Azure
# and vLLM pass-through of a model in the config. The calls under /v1/rag have no type:
# RAG holds the arguments only they have.
DEPLOYMENT_ONLY = ("agenerate_content", "agenerate_content_stream", "allm_passthrough_route")
RAG = {"retrieval_config", "ingest_options"}

# LiteLLM's name for the customer it bills, in metadata or, on some paths, in
# litellm_metadata.
CUSTOMER = "user_api_key_end_user_id"


class NoAnswer(Exception):
    """A 429, a 5xx or no connection. The next ask may be answered."""


class Misconfigured(Exception):
    """A wrong setting, or an answer that is not the gate's. Never a reason to serve."""


@contextlib.contextmanager
def connection():
    """A request that cannot be sent is a wrong setting. Any other failed one is no answer.
    The error's own text is not passed on: it can hold the key."""
    try:
        yield
    except (httpx.UnsupportedProtocol, httpx.LocalProtocolError, httpx.DecodingError, httpx.InvalidURL, UnicodeError) as err:
        raise Misconfigured("%s: check HARDCOUNT_URL" % type(err).__name__) from None
    except (httpx.TransportError, asyncio.TimeoutError) as err:
        raise NoAnswer(type(err).__name__) from None


def read(response):
    """(serve, reason, seconds to keep it). A redirect is not followed: it is no answer of the gate."""
    status = response.status_code
    if status == 429 or status >= 500:
        raise NoAnswer("HTTP %d" % status)
    try:
        answer = response.json() if status == 200 else None
    except ValueError:
        answer = None
    if not isinstance(answer, dict) or not isinstance(answer.get("serve"), bool):
        raise Misconfigured("HTTP %d, not an answer of Hardcount's gate" % status)
    return answer["serve"], str(answer.get("reason")), kept(answer.get("ask_again_seconds"))


def kept(seconds):
    """Between 1 and 5 seconds, whatever the server says."""
    try:
        return min(5.0, max(1.0, float(seconds)))
    except (TypeError, ValueError, OverflowError):
        return 1.0


def possible(customer):
    """Whether a customer of Hardcount can have this ID. A call for one that can't is refused."""
    try:
        customer.encode()
    except UnicodeError:
        return False
    return len(customer) <= MAX_ID_LENGTH


class Gate(CustomLogger):
    def __init__(self, url, key, on_error="serve", unknown="refuse", last_answer_seconds="300", top_up_url="", transport=None, clock=time.monotonic, held=HELD):
        super().__init__()
        for name, value in (("HARDCOUNT_URL", url), ("HARDCOUNT_INGEST_KEY", key)):
            if not value:
                raise Misconfigured(name + " is not set")
        for name, value in (("HARDCOUNT_ON_ERROR", on_error), ("HARDCOUNT_UNKNOWN_CUSTOMER", unknown)):
            if value not in ("serve", "refuse"):
                raise Misconfigured("%s is %r; set it to serve or refuse" % (name, value))
        if not all("!" <= c <= "~" for c in key):
            raise Misconfigured("HARDCOUNT_INGEST_KEY holds a space, a newline, or a character no key has")
        if not (str(last_answer_seconds).isdecimal() and int(last_answer_seconds) <= 3600):
            raise Misconfigured("HARDCOUNT_LAST_ANSWER_SECONDS is %r; set it to whole seconds, 0 to 3600" % (last_answer_seconds,))
        if top_up_url and not TOP_UP_URL.fullmatch(top_up_url):
            raise Misconfigured("HARDCOUNT_TOP_UP_URL is %r; set it to an http:// or https:// address in ASCII, with no spaces: percent-encode other characters" % (top_up_url,))
        self.url = url.rstrip("/") + "/v1/gate"
        self.headers = {"Authorization": "Bearer " + key}
        self.on_error, self.unknown = on_error, unknown
        self.last_answer_seconds = int(last_answer_seconds)
        self.refused = dict(REFUSED)
        if top_up_url:
            self.refused["credit_used_up"] = (402, CREDIT_USED_UP_AT % top_up_url)
        self.transport, self.clock, self.held = transport, clock, held
        self.answers = collections.OrderedDict()  # customer: (serve, reason, seconds to keep it, when it came)
        self.failed = collections.OrderedDict()  # customer: (the last ask's error, when)
        self.asking = {}  # customer: the ask in flight
        self.said = {}  # kind of failure: when it was last logged
        self.client = None

    def check(self):
        """Ask once, about no customer, and stop the proxy unless the gate answers or nothing does."""
        try:
            with connection(), httpx.Client(timeout=TIMEOUT) as client:
                response = client.get(self.url, headers=self.headers)
            answer = read(response)
        except NoAnswer as err:
            log.warning("hardcount: no answer from HARDCOUNT_URL at start (%s). Calls go by HARDCOUNT_ON_ERROR (%s) until there is one", err, self.on_error)
            return
        if answer[:2] != (False, "no_customer"):
            raise Misconfigured("what answers at HARDCOUNT_URL is not Hardcount's gate")

    def hold(self, held, customer, *value):
        """Keep value as the newest, and drop the oldest when there are too many."""
        held[customer] = value
        held.move_to_end(customer)
        if len(held) > self.held:
            held.popitem(last=False)

    async def ask(self, customer):
        if self.client is None:
            self.client = httpx.AsyncClient(timeout=TIMEOUT, transport=self.transport)
        try:
            with connection():
                response = await asyncio.wait_for(self.client.get(self.url, headers=self.headers, params={"external_customer_id": customer}), TIMEOUT)
            answer = read(response)
        except Exception as err:
            self.hold(self.failed, customer, err, self.clock())
            self.say(customer, err)
            raise
        self.failed.pop(customer, None)
        self.hold(self.answers, customer, *answer, self.clock())
        return answer

    async def answer(self, customer):
        """The held answer while it is fresh, or that of the one ask in flight for the customer.
        An ask that failed is not made again for a second. None when Hardcount cannot answer and
        the last answer is too old."""
        held = self.answers.get(customer)
        if held and self.clock() - held[3] < held[2]:
            return held
        try:
            failed = self.failed.get(customer)
            if failed and self.clock() - failed[1] < 1:
                raise failed[0].with_traceback(None)
            task = self.asking.get(customer)
            if task is None:
                task = asyncio.ensure_future(self.ask(customer))
                self.asking[customer] = task
                task.add_done_callback(lambda done: (self.asking.pop(customer, None), done.cancelled() or done.exception()))
            return await asyncio.shield(task)
        except NoAnswer:
            held = self.answers.get(customer)
            return held if held and self.clock() - held[3] < self.last_answer_seconds else None

    def say(self, customer, err):
        """Log a failed ask, at most one line a second for each kind of failure."""
        kind = next((k for k in (NoAnswer, Misconfigured) if isinstance(err, k)), Exception)
        if kind in self.said and self.clock() - self.said[kind] < 1:
            return
        self.said[kind] = self.clock()
        if kind is NoAnswer:
            log.warning("hardcount: no answer about customer %r: %s. The call goes by the last answer, else by HARDCOUNT_ON_ERROR (%s)", customer, err, self.on_error)
        elif kind is Misconfigured:
            log.error("hardcount: the ask about customer %r failed: %s. The call is refused", customer, err)
        else:
            log.error("hardcount: a fault of the plugin, for customer %r. The call is refused", customer, exc_info=err)

    async def decide(self, customer):
        """Returns when the customer may be served, and raises the refusal otherwise."""
        customer = str(customer or "")
        if not possible(customer):
            raise refusal(self.refused["unknown_customer"])
        try:
            answer = await self.answer(customer)
        except Exception as err:
            self.say(customer, err)
            raise refusal(MISCONFIGURED if isinstance(err, Misconfigured) else FAILED)
        if answer is None:
            if self.on_error == "refuse":
                raise refusal(UNAVAILABLE)
            return
        serve, reason = answer[:2]
        if serve or (self.unknown == "serve" and reason in ("unknown_customer", "no_customer")):
            return
        raise refusal(self.refused.get(reason, (403, "This customer is not served.")))

    # LiteLLM looks for this on the class itself, so it is never inherited.
    async def async_pre_call_hook(self, user_api_key_dict, cache, data, call_type):
        # end_user_id is the customer the spend record names, whatever the body
        # or a header says: LiteLLM has already chosen between them.
        if getattr(call_type, "value", call_type) not in NOT_ASKED:
            await self.decide(getattr(user_api_key_dict, "end_user_id", None))
        return data

    # For the routes that reach a provider with no pre-call hook. LiteLLM has put the
    # customer it bills in one of the two places; a caller can put another in the other,
    # so each one named there is asked about. With a fallback configured this runs once
    # for each deployment tried.
    async def async_pre_call_deployment_hook(self, kwargs, call_type):
        if getattr(call_type, "value", call_type) not in DEPLOYMENT_ONLY and RAG.isdisjoint(kwargs):
            return
        places = [kwargs.get("metadata"), kwargs.get("litellm_metadata")]
        named = {str(place[CUSTOMER] or "") for place in places if isinstance(place, dict) and CUSTOMER in place}
        try:
            for customer in named or {""}:
                await self.decide(customer)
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
        top_up_url=os.environ.get("HARDCOUNT_TOP_UP_URL", ""),
    )
    gate.check()
    return gate


def __getattr__(name):
    """gate is made when LiteLLM loads it, so a test can import this file without settings."""
    if name == "gate":
        globals()["gate"] = made = from_environment()
        return made
    raise AttributeError(name)
