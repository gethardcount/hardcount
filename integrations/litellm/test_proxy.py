"""The plugin in a real LiteLLM proxy. The providers and Hardcount are mocked in this process.

With HARDCOUNT_TEST_URL and HARDCOUNT_TEST_SECRET_KEY (a test-mode secret key) set,
one more test runs against a real Hardcount: it makes a plan and customers there.
"""
import contextlib
import http.server
import json
import os
import pathlib
import shutil
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

import pytest

HERE = pathlib.Path(__file__).parent
MASTER_KEY = "sk-test"
KEY = "hc_ingest_test_x"
CUSTOMER, END_USER = "x-litellm-customer-id", "x-litellm-end-user-id"
MESSAGES = [{"role": "user", "content": "hi"}]
# Model names that make LiteLLM put the customer of a generateContent call elsewhere.
ELSEWHERE = ["support-assistant", "my-thread", "my-responses", "my-files", "my-batches"]
CONTENTS = {"contents": [{"role": "user", "parts": [{"text": "hi"}]}]}


def serve(handler):
    httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    return "http://127.0.0.1:%d" % httpd.server_port


class Mock(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def body(self):
        raw = self.rfile.read(int(self.headers.get("content-length") or 0))
        with contextlib.suppress(ValueError):
            return json.loads(raw or b"{}")
        return {}

    def send(self, status, obj):
        raw = obj if isinstance(obj, bytes) else json.dumps(obj).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


RUN = {"id": "run_x", "object": "thread.run", "created_at": 1, "thread_id": "thread_x", "assistant_id": "asst_x", "status": "completed",
       "model": "gpt-5.4", "instructions": "", "tools": [], "metadata": {}}


class Provider(Mock):
    """OpenAI, Anthropic and Gemini. calls is every request; one for the model fails is answered 429."""
    calls, fails = [], None

    def do_GET(self):
        Provider.calls.append("GET " + self.path)
        path = self.path.split("?")[0]
        batch = {"id": "batch_x", "object": "batch", "endpoint": "/v1/chat/completions", "input_file_id": "f",
                 "completion_window": "24h", "status": "completed", "created_at": 1}
        file = {"id": "file-x", "object": "file", "bytes": 1, "created_at": 1, "filename": "f", "purpose": "batch", "status": "processed"}
        one = RUN if "/runs/" in path else file if path.endswith("file-x") else batch if path.endswith("batch_x") else None
        self.send(200, one or {"object": "list", "data": [file if path.endswith("/files") else batch]})

    def do_POST(self):
        body, path = self.body(), self.path.split("?")[0]
        if Provider.fails and Provider.fails in path:
            Provider.calls.append("429 " + path)
            return self.send(429, {"error": {"code": 429, "message": "slow down", "status": "RESOURCE_EXHAUSTED"}})
        Provider.calls.append("POST " + path)
        usage = {"prompt_tokens": 10, "completion_tokens": 20, "total_tokens": 30}
        if path.endswith("/chat/completions"):
            return self.send(200, {"id": "chatcmpl-" + uuid.uuid4().hex, "object": "chat.completion", "created": 1, "model": "gpt-5.4", "usage": usage,
                                   "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}]})
        if path.endswith("/completions"):
            return self.send(200, {"id": "cmpl-x", "object": "text_completion", "created": 1, "model": "gpt-5.4", "usage": usage,
                                   "choices": [{"index": 0, "text": "ok", "finish_reason": "stop"}]})
        if path.endswith("/messages"):
            return self.send(200, {"id": "msg_" + uuid.uuid4().hex, "type": "message", "role": "assistant", "model": "claude-sonnet-4-5-20250929",
                                   "content": [{"type": "text", "text": "ok"}], "stop_reason": "end_turn", "stop_sequence": None,
                                   "usage": {"input_tokens": 10, "output_tokens": 20}})
        if path.endswith("/responses"):
            return self.send(200, {"id": "resp_" + uuid.uuid4().hex, "object": "response", "created_at": 1, "status": "completed", "model": "gpt-5.4",
                                   "output": [{"type": "message", "id": "m", "status": "completed", "role": "assistant",
                                               "content": [{"type": "output_text", "text": "ok", "annotations": []}]}],
                                   "usage": {"input_tokens": 10, "output_tokens": 20, "total_tokens": 30}})
        if path.endswith("/embeddings"):
            return self.send(200, {"object": "list", "model": "text-embedding-3-small", "usage": {"prompt_tokens": 8, "total_tokens": 8},
                                   "data": [{"object": "embedding", "index": 0, "embedding": [0.1]}]})
        if path.endswith("/images/generations"):
            return self.send(200, {"created": 1, "data": [{"b64_json": "aGk="}]})
        if path.endswith("/runs"):
            return self.send(200, RUN)
        if path.endswith("/search"):
            return self.send(200, {"object": "vector_store.search_results.page", "search_query": "hi", "data": []})
        if path.endswith("/files"):
            return self.send(200, {"id": "file-x", "object": "file", "bytes": 1, "created_at": 1, "filename": "f", "purpose": "assistants"})
        if path.endswith("/batches"):
            return self.send(200, {"id": "batch_x", "object": "batch", "endpoint": "/v1/chat/completions", "input_file_id": "file-x",
                                   "completion_window": "24h", "status": "validating", "created_at": 1})
        if "generatecontent" in path.lower():
            return self.send(200, {"candidates": [{"content": {"role": "model", "parts": [{"text": "ok"}]}, "finishReason": "STOP", "index": 0}],
                                   "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 20, "totalTokenCount": 30}})
        self.send(404, {"error": "no route " + path})


class Hardcount(Mock):
    """Customers whose ID starts with "zero" have no credit left. status answers every ask so;
    a status below 400 is of something else at the address."""
    asked, records, status = [], [], 200

    def do_GET(self):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query)
        customer = query.get("external_customer_id", [""])[0].strip()
        Hardcount.asked.append(customer)
        if Hardcount.status == "html":
            return self.send(200, b"<!doctype html>")
        if Hardcount.status in (301, 308):
            self.send_response(Hardcount.status)
            self.send_header("location", "/served?" + urllib.parse.urlencode({"external_customer_id": "good"}))
            self.send_header("content-length", "0")
            return self.end_headers()
        if Hardcount.status != 200 or self.headers.get("authorization") != "Bearer " + KEY:
            return self.send(Hardcount.status if Hardcount.status != 200 else 401, {})
        reason = "credit_used_up" if customer.startswith("zero") else "credit_left" if customer else "no_customer"
        self.send(200, {"serve": reason == "credit_left", "reason": reason, "external_customer_id": customer, "ask_again_seconds": 5})

    def do_POST(self):
        records = self.body()
        Hardcount.records.extend(records if isinstance(records, list) else [records])
        self.send(200, {})


class Proxy:
    def __init__(self, directory, env, hardcount=None, key=KEY):
        self.provider, self.hardcount = serve(Provider), hardcount or serve(Hardcount)
        self.directory = pathlib.Path(directory)
        shutil.copy(HERE / "hardcount_litellm.py", self.directory)
        provider = self.provider
        config = {
            "model_list": [
                {"model_name": name, "litellm_params": {"model": model, "api_base": provider + base, "api_key": "x"}}
                for name, model, base in (
                    ("claude", "anthropic/claude-sonnet-4-5-20250929", ""), ("gpt", "openai/gpt-5.4", "/v1"),
                    ("embed", "openai/text-embedding-3-small", "/v1"), ("image", "openai/gpt-image-1", "/v1"),
                    ("gemini", "gemini/gemini-2.5-flash", "/v1beta"), ("gemini", "gemini/gemini-2.0-flash", "/v1beta"),
                    ("backup", "gemini/gemini-1.5-flash", "/v1beta"), *((name, "gemini/gemini-2.5-flash", "/v1beta") for name in ELSEWHERE),
                    ("azure-gpt", "azure/gpt-5.4", ""), ("vllm-gpt", "hosted_vllm/gpt-5.4", "/v1"),
                )
            ],
            "assistant_settings": {"custom_llm_provider": "openai", "litellm_params": {"api_key": "x", "api_base": provider + "/v1"}},
            "router_settings": {"num_retries": 2, "allowed_fails": 1, "cooldown_time": 120, "fallbacks": [{"gemini": ["backup"]}]},
            "litellm_settings": {"callbacks": ["hardcount", "hardcount_litellm.gate"]},
            "callback_settings": {"hardcount": {"callback_type": "generic_api", "endpoint": self.hardcount + "/v1/integrations/litellm/spend",
                                                "headers": {"Authorization": "Bearer " + key}}},
            "general_settings": {"master_key": MASTER_KEY},
        }
        (self.directory / "config.yaml").write_text(json.dumps(config))  # JSON is YAML
        self.env = {**os.environ, "LITELLM_LOCAL_MODEL_COST_MAP": "True", "DEFAULT_FLUSH_INTERVAL_SECONDS": "1", "PYTHONUNBUFFERED": "1",
                    "OPENAI_API_BASE": provider + "/v1", "OPENAI_API_KEY": "x", "ANTHROPIC_API_BASE": provider, "ANTHROPIC_API_KEY": "x",
                    "AZURE_API_BASE": provider, "AZURE_API_KEY": "x", "AZURE_API_VERSION": "2024-10-21", "HARDCOUNT_URL": self.hardcount, "HARDCOUNT_INGEST_KEY": key, **env}
        self.url = None

    def __enter__(self):
        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Mock) as free:
            port = free.server_port
        self.url = "http://127.0.0.1:%d" % port
        self.log = open(self.directory / "proxy.log", "w")
        litellm = pathlib.Path(sys.executable).parent / "litellm"
        self.process = subprocess.Popen([litellm, "--config", "config.yaml", "--port", str(port), "--host", "127.0.0.1"],
                                        cwd=self.directory, env=self.env, stdout=self.log, stderr=subprocess.STDOUT)
        return self

    def __exit__(self, *error):
        self.process.terminate()
        try:
            self.process.wait(20)
        except subprocess.TimeoutExpired:
            self.process.kill()
        self.log.close()

    def up(self, seconds=90):
        """Whether the proxy answers before it ends or the time is over."""
        end = time.monotonic() + seconds
        while time.monotonic() < end and self.process.poll() is None:
            with contextlib.suppress(OSError):
                urllib.request.urlopen(self.url + "/health/liveliness", timeout=1).read()
                return True
            time.sleep(0.3)
        return False

    def call(self, path, body=None, customer=None, headers=None):
        headers = {"authorization": "Bearer " + MASTER_KEY, "content-type": "application/json", **(headers or {})}
        if customer:
            headers[CUSTOMER] = customer
        request = urllib.request.Request(self.url + path, headers=headers, data=json.dumps(body).encode() if body is not None else None)
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                return response.status, response.read().decode()
        except urllib.error.HTTPError as error:
            return error.code, error.read().decode()


@pytest.fixture(scope="module")
def proxy(tmp_path_factory):
    Hardcount.status = 200
    with Proxy(tmp_path_factory.mktemp("proxy"), {}) as running:
        assert running.up(), (running.directory / "proxy.log").read_text()[-3000:]
        yield running


def chat(**extra):
    return {"model": "gpt", "messages": MESSAGES, **extra}


# Every route that makes new work: its path and body.
ROUTES = {
    "chat": ("/v1/chat/completions", chat()),
    "chat, streamed": ("/v1/chat/completions", chat(stream=True)),
    "completions": ("/v1/completions", {"model": "gpt", "prompt": "hi"}),
    "messages": ("/v1/messages", {"model": "claude", "max_tokens": 5, "messages": MESSAGES}),
    "responses": ("/v1/responses", {"model": "gpt", "input": "hi"}),
    "embeddings": ("/v1/embeddings", {"model": "embed", "input": "hi"}),
    "images": ("/v1/images/generations", {"model": "image", "prompt": "hi"}),
    "batches": ("/v1/batches", {"input_file_id": "file-x", "endpoint": "/v1/chat/completions", "completion_window": "24h"}),
    "openai pass-through": ("/openai/v1/chat/completions", {"model": "gpt-5.4", "messages": MESSAGES}),
    "anthropic pass-through": ("/anthropic/v1/messages", {"model": "claude-sonnet-4-5-20250929", "max_tokens": 5, "messages": MESSAGES}),
    "generateContent": ("/v1beta/models/gemini:generateContent", CONTENTS),
    "generateContent, streamed": ("/v1beta/models/gemini:streamGenerateContent", CONTENTS),
    "generateContent under /models": ("/models/gemini:generateContent", CONTENTS),
    "generateContent of an OpenAI model": ("/v1beta/models/gpt:generateContent", CONTENTS),
    "generateContent of a Claude model": ("/v1beta/models/claude:generateContent", CONTENTS),
    **{"generateContent of " + name: ("/v1beta/models/%s:generateContent" % name, CONTENTS) for name in ELSEWHERE},
    "generateContent of support-assistant, streamed": ("/models/support-assistant:streamGenerateContent", CONTENTS),
    "a RAG query": ("/v1/rag/query", {"model": "gpt", "messages": MESSAGES, "retrieval_config": {"vector_store_id": "vs_x", "custom_llm_provider": "openai"}}),
    "a RAG ingest": ("/v1/rag/ingest", {"file": {"filename": "a.txt", "content": "aGk=", "content_type": "text/plain"},
                                        "ingest_options": {"vector_store": {"custom_llm_provider": "openai", "vector_store_id": "vs_x"}}}),
    "azure pass-through": ("/azure/openai/deployments/gpt-5.4/chat/completions?api-version=2024-10-21", {"messages": MESSAGES}),
}


@pytest.mark.parametrize("route", ROUTES)
def test_a_customer_at_zero_is_refused_and_nothing_is_sent(proxy, route):
    path, body = ROUTES[route]
    before = len(Provider.calls)
    status, text = proxy.call(path, body, "good")
    assert status == 200 and len(Provider.calls) > before, text
    before = len(Provider.calls)
    status, text = proxy.call(path, body, "zero")
    assert status == 402 and "prepaid credit is used up" in text, text
    assert Provider.calls[before:] == []


@pytest.mark.parametrize("path, body", [
    ("/azure/openai/deployments/azure-gpt/chat/completions?api-version=2024-10-21", {"messages": MESSAGES}),
    ("/vllm/v1/chat/completions", {"model": "vllm-gpt", "messages": MESSAGES}),
])
def test_the_pass_through_of_a_model_in_the_config(proxy, path, body):
    """1.83.9 names no customer here, and so does not bill the one the call names. A later version names it."""
    asked = len(Hardcount.asked)
    status, text = proxy.call(path, body, "good")
    assert (status, set(Hardcount.asked[asked:])) in ((200, {"good"}), (200, set())) or (status == 403 and "names no customer" in text), text
    before = len(Provider.calls)
    assert {proxy.call(path, body, customer)[0] for customer in ("zero", None)} <= {402, 403} and Provider.calls[before:] == []


def test_a_run_is_not_gated(proxy):
    """The page says so."""
    before, asked = len(Provider.calls), len(Hardcount.asked)
    status, text = proxy.call("/v1/threads/thread_x/runs", {"assistant_id": "asst_x"}, "zero")
    assert status == 200 and len(Provider.calls) > before and Hardcount.asked[asked:] == [], text


@pytest.mark.parametrize("path", ["/v1/batches/batch_x", "/v1/batches", "/v1/files", "/v1/files/file-x"])
def test_a_customer_at_zero_still_reads(proxy, path):
    status, text = proxy.call(path, customer="zero")
    assert status == 200, text


def messages(**extra):
    return {"model": "claude", "max_tokens": 5, "messages": MESSAGES, **extra}


# Every way to name the customer: the body and the headers. It is the one the spend
# record bills.
@pytest.mark.parametrize("name, path, body, headers", [
    ("user", "/v1/chat/completions", chat(user="{id}"), {}),
    ("the header", "/v1/chat/completions", chat(), {CUSTOMER: "{id}"}),
    ("the other header", "/v1/chat/completions", chat(), {END_USER: "{id}"}),
    ("the header before user", "/v1/chat/completions", chat(user="zero-other"), {CUSTOMER: "{id}"}),
    ("the other header before user", "/v1/chat/completions", chat(user="zero-other"), {END_USER: "{id}"}),
    ("the header before the other header", "/v1/chat/completions", chat(user="zero-other"), {END_USER: "zero-other", CUSTOMER: "{id}"}),
    ("metadata.user_id", "/v1/messages", messages(metadata={"user_id": "{id}"}), {}),
    ("the header before metadata.user_id", "/v1/messages", messages(metadata={"user_id": "zero-other"}), {CUSTOMER: "{id}"}),
    ("safety_identifier", "/v1/responses", {"model": "gpt", "input": "hi", "safety_identifier": "{id}"}, {}),
    ("metadata of LiteLLM's own", "/v1/chat/completions", chat(user="{id}", metadata={"user_api_key_end_user_id": "zero-other"}), {}),
    ("generateContent, the header", "/v1beta/models/gemini:generateContent", CONTENTS, {CUSTOMER: "{id}"}),
    ("generateContent, user", "/v1beta/models/gemini:generateContent", {**CONTENTS, "user": "{id}"}, {}),
    ("generateContent, metadata of LiteLLM's own", "/v1beta/models/gemini:generateContent", {**CONTENTS, "metadata": {"user_api_key_end_user_id": "zero-other"}}, {CUSTOMER: "{id}"}),
    *(("generateContent of " + name, "/v1beta/models/%s:generateContent" % name, CONTENTS, {CUSTOMER: "{id}"}) for name in ELSEWHERE),
    ("pass-through, the header", "/openai/v1/chat/completions", {"model": "gpt-5.4", "messages": MESSAGES, "user": "zero-other"}, {CUSTOMER: "{id}"}),
])
def test_the_gated_customer_is_the_billed_one(proxy, name, path, body, headers):
    customer = "good-" + uuid.uuid4().hex[:8]
    body = json.loads(json.dumps(body).replace("{id}", customer))
    asked = len(Hardcount.asked)
    status, text = proxy.call(path, body, headers={k: v.replace("{id}", customer) for k, v in headers.items()})
    assert status == 200, text
    assert set(Hardcount.asked[asked:]) == {customer}
    end = time.monotonic() + 20
    while not (record := [r for r in Hardcount.records if r and r.get("end_user") == customer]) and time.monotonic() < end:
        time.sleep(0.2)
    assert record and record[0]["status"] == "success", "no record bills %s" % customer


# A caller's own metadata names a customer with credit in the place LiteLLM does not use.
@pytest.mark.parametrize("path, body", [
    ("/v1beta/models/gemini:generateContent", {**CONTENTS, "litellm_metadata": {"user_api_key_end_user_id": "good"}}),
    ("/v1beta/models/my-responses:generateContent", {**CONTENTS, "metadata": {"user_api_key_end_user_id": "good"}}),
])
@pytest.mark.parametrize("customer, want", [("zero", 402), (None, 403)])
def test_a_caller_cannot_put_another_customer_beside_the_billed_one(proxy, path, body, customer, want):
    before = len(Provider.calls)
    status, text = proxy.call(path, body, customer)
    assert status == want and Provider.calls[before:] == [], text


@pytest.mark.parametrize("path, body", [
    ("/v1/chat/completions", chat()), ("/v1beta/models/gemini:generateContent", CONTENTS), ("/v1beta/models/support-assistant:generateContent", CONTENTS),
    ("/v1/rag/query", ROUTES["a RAG query"][1]),
])
def test_a_call_with_no_customer_is_refused(proxy, path, body):
    before = len(Provider.calls)
    status, text = proxy.call(path, body)
    assert status == 403 and "names no customer" in text and Provider.calls[before:] == [], text


def serving(proxy, path, body, calls=20):
    """Which of the provider's models served a good customer's calls. All of them are served."""
    before = len(Provider.calls)
    assert [proxy.call(path, body, "good")[0] for _ in range(calls)] == [200] * calls
    return {call.split("/models/")[1].split(":")[0] for call in Provider.calls[before:] if not call.startswith("429")}


def test_a_refusal_costs_no_other_customer_a_call(tmp_path):
    """Two deployments of one model, retries and a fallback: a refused customer gets one
    402 a call with nothing sent, and takes no deployment out of rotation."""
    plain = "/v1beta/models/gemini:generateContent"
    streamed = "/v1beta/models/gemini:streamGenerateContent"
    routes = [(plain, CONTENTS), (streamed, CONTENTS), ("/v1/chat/completions", {"model": "gemini", "messages": MESSAGES})]
    both = {"gemini-2.5-flash", "gemini-2.0-flash"}
    with Proxy(tmp_path, {}) as running:
        assert running.up()
        assert [serving(running, *route) for route in routes] == [both] * 3
        before, asked, start = len(Provider.calls), len(Hardcount.asked), time.monotonic()
        refused = [running.call(path, CONTENTS, "zero-rotation")[0] for path in [plain] * 6 + [streamed] * 4]
        assert refused == [402] * 10 and Provider.calls[before:] == []
        # One ask for ten calls and their fallbacks, and one more for every 5 seconds.
        assert len(Hardcount.asked) - asked <= 1 + (time.monotonic() - start) / 5 and set(Hardcount.asked[asked:]) == {"zero-rotation"}
        assert [serving(running, *route) for route in routes] == [both] * 3

        # The control: a provider's own 429 does take a deployment out of rotation.
        Provider.fails = "gemini-2.5-flash"
        try:
            for _ in range(30):  # it takes two failures, and the deployment is picked at random
                running.call("/v1/chat/completions", {"model": "gemini", "messages": MESSAGES}, "good")
        finally:
            Provider.fails = None
        assert [serving(running, *route) for route in routes] == [{"gemini-2.0-flash"}] * 3


@pytest.mark.parametrize("env, status, starts", [
    ({}, 401, False), ({}, 404, False), ({}, 301, False), ({}, 308, False), ({}, "html", False),
    ({"HARDCOUNT_INGEST_KEY": "wrong"}, 200, False), ({"HARDCOUNT_INGEST_KEY": ""}, 200, False), ({"HARDCOUNT_URL": "localhost:8080"}, 200, False),
    ({"HARDCOUNT_ON_ERROR": "maybe"}, 200, False), ({"HARDCOUNT_LAST_ANSWER_SECONDS": "abc"}, 200, False), ({}, 503, True),
])
def test_the_start(tmp_path, env, status, starts):
    Hardcount.status = status
    try:
        with Proxy(tmp_path, env) as running:
            up = running.up()
            # The proxy must end, and not serve without the gate.
            assert up == starts and (running.process.poll() is None) == starts, (tmp_path / "proxy.log").read_text()[-1500:]
            if up:
                assert running.call("/v1/chat/completions", chat(), "good")[0] == 200  # HARDCOUNT_ON_ERROR is serve
    finally:
        Hardcount.status = 200


def test_an_outage_serves_by_the_last_answer(tmp_path):
    Hardcount.status = 200
    try:
        with Proxy(tmp_path, {"HARDCOUNT_ON_ERROR": "refuse"}) as running:
            assert running.up()
            path, body = ROUTES["chat"]
            assert [running.call(path, body, c)[0] for c in ("good", "zero")] == [200, 402]
            Hardcount.status = 503
            time.sleep(5.2)  # the answers are no longer fresh
            assert [running.call(path, body, c)[0] for c in ("good", "zero", "good-new")] == [200, 402, 503]
            # Each refused call asks once and is answered at once, on every route. 1.83.9
            # answers 424 on generateContent; a later version gates it before and answers 503.
            rotation = [("/v1beta/models/gemini:generateContent", CONTENTS), ("/v1beta/models/gemini:streamGenerateContent", CONTENTS),
                        ("/v1/chat/completions", {"model": "gemini", "messages": MESSAGES})]
            asked, sent, start = len(Hardcount.asked), len(Provider.calls), time.monotonic()
            codes = [running.call(*route, "good-outage-%d" % i)[0] for i, route in enumerate(rotation * 3)]
            assert set(codes) <= {424, 503} and Provider.calls[sent:] == []
            assert len(Hardcount.asked) - asked == 9 and time.monotonic() - start < 20
            # What is not the gate's answer never serves, whatever the last answer was.
            for status in (401, 301, "html"):
                Hardcount.status = status
                time.sleep(1.1)  # a failed ask is held for a second
                assert [running.call(path, body, c)[0] for c in ("good", "good-new")] == [503, 503], status
            Hardcount.status = 200
            time.sleep(1.1)
            # No deployment was taken out of rotation.
            assert [serving(running, *route) for route in rotation] == [{"gemini-2.5-flash", "gemini-2.0-flash"}] * 3
    finally:
        Hardcount.status = 200


@pytest.mark.skipif(not os.environ.get("HARDCOUNT_TEST_URL"), reason="needs a real Hardcount")
def test_a_real_hardcount(tmp_path):
    """Refused at zero, served after a grant, refused once the usage has used it up, served after the next."""
    url, secret, run = os.environ["HARDCOUNT_TEST_URL"].rstrip("/"), os.environ["HARDCOUNT_TEST_SECRET_KEY"], uuid.uuid4().hex[:8]

    def api(method, path, body=None, may_exist=False):
        request = urllib.request.Request(url + path, method=method, data=json.dumps(body).encode() if body is not None else None,
                                         headers={"authorization": "Bearer " + secret, "content-type": "application/json"})
        try:
            with urllib.request.urlopen(request, timeout=30) as response:
                return json.loads(response.read())
        except urllib.error.HTTPError as error:
            if may_exist and error.code == 409:
                return None
            raise AssertionError("%s %s: %d %s" % (method, path, error.code, error.read().decode())) from error

    key = api("POST", "/v1/api-keys", {"name": "plugin test", "key_type": "ingest"})["raw_key"]
    api("POST", "/v1/meters", {"event_name": "tokens", "name": "Tokens", "unit": "tokens"}, may_exist=True)
    meter = next(m["id"] for m in api("GET", "/v1/meters?limit=100")["data"] if m["event_name"] == "tokens")
    plan = api("POST", "/v1/plans", {"code": "gate-" + run, "name": "Gate", "currency": "USD", "billing_interval": "monthly", "base_amount_cents": 0,
                                     "prices": [{"meter_id": meter, "mode": "per_unit", "unit_amount_cents": "1"}]})["id"]
    customer = "gate-" + run
    ident = api("POST", "/v1/customers", {"external_id": customer, "display_name": customer})["id"]
    api("POST", "/v1/subscriptions", {"code": customer, "display_name": customer, "customer_id": ident, "plan_id": plan})

    with Proxy(tmp_path, {}, hardcount=url, key=key) as running:
        assert running.up(), (tmp_path / "proxy.log").read_text()[-2000:]

        def until(want, seconds):
            end = time.monotonic() + seconds
            while (status := running.call("/v1/chat/completions", chat(user=customer))[0]) != want:
                assert time.monotonic() < end, "%d, want %d within %d s" % (status, want, seconds)
                time.sleep(0.5)

        def grant(cents):
            api("POST", "/v1/credits/grant", {"customer_id": ident, "currency": "USD", "amount_cents": cents, "description": "prepaid"})

        assert running.call("/v1/chat/completions", chat(user="unknown-" + run))[0] == 403
        until(402, 5)
        grant(100)  # a call is 30 tokens, 30 cents
        until(200, 7)
        until(402, 60)
        grant(10000)  # more than the calls served past zero used
        until(200, 7)
    usage = api("GET", "/v1/usage-events?customer_id=%s&limit=100" % ident)["data"]
    assert len(usage) >= 8, usage
