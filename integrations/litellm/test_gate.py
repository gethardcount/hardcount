"""The gate's decisions, against a fake Hardcount in this process."""
import asyncio
import http.server
import json
import pathlib
import threading
import types

import httpx
import pytest
from fastapi import HTTPException

import hardcount_litellm
from hardcount_litellm import Gate, Misconfigured

SERVE = {"serve": True, "reason": "credit_left", "ask_again_seconds": 5}
ZERO = {"serve": False, "reason": "credit_used_up", "ask_again_seconds": 5}


def refused(reason):
    return {"serve": False, "reason": reason, "ask_again_seconds": 5}


class Hardcount:
    """Answers each ask with the next of answers, the last one again and again."""

    def __init__(self, *answers, wait=0.0):
        self.answers, self.wait, self.asked, self.headers = list(answers), wait, [], []

    async def __call__(self, request):
        self.asked.append(request.url.params.get("external_customer_id"))
        self.headers.append(request.headers.get("authorization"))
        await asyncio.sleep(self.wait)
        answer = self.answers.pop(0) if len(self.answers) > 1 else self.answers[0]
        if isinstance(answer, Exception):
            raise answer
        status, body = answer if isinstance(answer, tuple) else (200, answer)
        return httpx.Response(status, json=body)


class Clock:
    now = 1000.0


@pytest.fixture
def clock(monkeypatch):
    monkeypatch.setattr(hardcount_litellm.time, "monotonic", lambda: Clock.now)
    Clock.now = 1000.0
    return Clock


def make(hardcount, **settings):
    return Gate("http://hardcount/", "hc_ingest_test_x", transport=httpx.MockTransport(hardcount), **settings)


async def call(gate, customer="acme", call_type="acompletion", data=None):
    """The status the caller gets: 200 when the call goes on."""
    key = types.SimpleNamespace(end_user_id=customer)
    data = {} if data is None else data
    try:
        assert await gate.async_pre_call_hook(key, None, data, call_type) is data
    except HTTPException as err:
        assert err.detail
        return err.status_code
    return 200


def statuses(gate, *customers, **kw):
    async def run():
        return [await call(gate, c, **kw) for c in customers]
    return asyncio.run(run())


@pytest.mark.parametrize("answer, unknown, want", [
    (SERVE, "refuse", 200),
    ({"serve": True, "reason": "not_gated", "ask_again_seconds": 5}, "refuse", 200),
    (ZERO, "refuse", 402),
    (ZERO, "serve", 402),
    (refused("no_subscription"), "serve", 403),
    (refused("archived_customer"), "serve", 403),
    (refused("unknown_customer"), "refuse", 403),
    (refused("unknown_customer"), "serve", 200),
    (refused("no_customer"), "refuse", 403),
    (refused("no_customer"), "serve", 200),
    (refused("a reason of a later server"), "serve", 403),
])
def test_the_server_decides(answer, unknown, want):
    assert statuses(make(Hardcount(answer), unknown=unknown), "acme") == [want]


@pytest.mark.parametrize("answer", [(503, {}), (401, {})])
def test_an_outage_on_the_generate_content_routes_is_not_sent_again(answer):
    gate = make(Hardcount(answer), on_error="refuse")
    with pytest.raises(HTTPException) as err:
        asyncio.run(gate.async_pre_call_deployment_hook({"metadata": {"user_api_key_end_user_id": "acme"}}, types.SimpleNamespace(value="agenerate_content")))
    assert err.value.status_code == 424 and statuses(gate, "acme") == [503]


def test_no_refusal_is_one_litellm_sends_again():
    assert {status for status, _ in hardcount_litellm.REFUSED.values()} == {402, 403}


def test_it_asks_about_the_customer_litellm_bills():
    hardcount = Hardcount(SERVE)
    key = types.SimpleNamespace(end_user_id="billed")
    asyncio.run(make(hardcount).async_pre_call_hook(key, None, {"user": "body", "metadata": {"user_id": "other"}}, "acompletion"))
    asyncio.run(call(make(hardcount), None))
    assert hardcount.asked == ["billed", ""]
    assert hardcount.headers[0] == "Bearer hc_ingest_test_x"


@pytest.mark.parametrize("call_type, asked", [
    ("acompletion", True), ("atext_completion", True), ("aembedding", True), ("anthropic_messages", True), ("aresponses", True),
    ("image_generation", True), ("acreate_batch", True), ("pass_through_endpoint", True), ("_arealtime", True), ("a later call type", True),
    ("aretrieve_batch", False), ("alist_batches", False), ("acancel_batch", False), ("afile_content", False), ("aget_responses", False), ("adelete_responses", False),
])
def test_reads_are_not_asked_about(call_type, asked):
    hardcount = Hardcount(ZERO)
    assert statuses(make(hardcount), "acme", call_type=call_type) == [402 if asked else 200]
    assert bool(hardcount.asked) == asked


def test_what_hardcount_bills_is_asked_about():
    """The call types LiteLLM can put on a billed record, from Hardcount's own inventory."""
    inventory = pathlib.Path(__file__).parents[2] / "internal/integrations/litellm/testdata/litellm-1.83.9-call-types.tsv"
    rows = [line.split("\t") for line in inventory.read_text().splitlines() if not line.startswith("#")]
    billed = {row[0] for row in rows if row[1] == "bill"}
    assert len(billed) > 20 and not billed & hardcount_litellm.NOT_ASKED
    assert hardcount_litellm.NOT_ASKED <= {row[0] for row in rows}  # no name LiteLLM does not have


@pytest.mark.parametrize("call_type, customer, want", [
    ("agenerate_content", "acme", 402),
    ("agenerate_content_stream", "acme", 402),
    ("acompletion", "acme", None),  # already asked about
    (None, "acme", None),
])
def test_the_generate_content_routes(call_type, customer, want):
    hardcount = Hardcount(ZERO)
    enum = types.SimpleNamespace(value=call_type) if call_type else None

    async def run():
        return await make(hardcount).async_pre_call_deployment_hook({"metadata": {"user_api_key_end_user_id": customer}}, enum)
    if want is None:
        assert asyncio.run(run()) is None and hardcount.asked == []
    else:
        with pytest.raises(HTTPException) as err:
            asyncio.run(run())
        assert err.value.status_code == want and hardcount.asked == [customer]


def test_an_answer_is_kept_as_long_as_the_server_says(clock):
    hardcount = Hardcount(SERVE, ZERO)
    gate = make(hardcount)

    async def run():
        got = [await call(gate)]
        clock.now += 4.9
        got.append(await call(gate))
        clock.now += 0.2
        got.append(await call(gate))
        return got
    assert asyncio.run(run()) == [200, 200, 402]
    assert len(hardcount.asked) == 2


def test_one_ask_at_a_time_for_a_customer():
    hardcount = Hardcount(SERVE, wait=0.05)
    gate = make(hardcount)

    async def run():
        return await asyncio.gather(*(call(gate, c) for c in ["acme"] * 20 + ["other"]))
    assert asyncio.run(run()) == [200] * 21
    assert sorted(hardcount.asked) == ["acme", "other"]


def test_a_caller_that_goes_away_does_not_end_the_ask():
    hardcount = Hardcount(ZERO, wait=0.05)
    gate = make(hardcount)

    async def run():
        first = asyncio.ensure_future(call(gate))
        second = asyncio.ensure_future(call(gate))
        await asyncio.sleep(0.01)
        first.cancel()
        return await second
    assert asyncio.run(run()) == 402
    assert len(hardcount.asked) == 1


@pytest.mark.parametrize("failure", [(503, {}), (500, {}), (429, {}), httpx.ConnectError("refused"), httpx.ReadTimeout("slow")])
@pytest.mark.parametrize("last, on_error, age, want", [
    (SERVE, "refuse", 299, 200),  # the last answer, whatever the setting
    (ZERO, "serve", 299, 402),
    (SERVE, "refuse", 301, 503),  # too old: the setting
    (ZERO, "serve", 301, 200),
    (None, "serve", 0, 200),  # none held
    (None, "refuse", 0, 503),
])
def test_when_hardcount_cannot_answer(clock, failure, last, on_error, age, want):
    gate = make(Hardcount(*([last] if last else []), failure), on_error=on_error, last_answer_seconds=300)

    async def run():
        if last:
            await call(gate)
            clock.now += age
        return await call(gate)
    assert asyncio.run(run()) == want


@pytest.mark.parametrize("status", [400, 401, 403, 404, 422])
def test_a_wrong_call_never_serves(clock, status):
    gate = make(Hardcount(SERVE, (status, {})), on_error="serve", unknown="serve")

    async def run():
        got = [await call(gate)]
        clock.now += 6
        return got + [await call(gate), await call(gate, "other")]
    assert asyncio.run(run()) == [200, 503, 503]


@pytest.mark.parametrize("body", [[], {}, {"serve": "yes"}, "text"])
def test_an_answer_that_is_not_the_gates_never_serves(body):
    assert statuses(make(Hardcount((200, body)), on_error="serve"), "acme") == [503]


@pytest.mark.parametrize("failure, want", [((503, {}), 200), ((401, {}), 503)])
def test_a_failed_ask_is_not_made_again_for_a_second(clock, failure, want):
    hardcount = Hardcount(failure, failure, SERVE)
    gate = make(hardcount, on_error="serve")

    async def run():
        got = [await call(gate) for _ in range(3)] + [await call(gate, "other")]
        clock.now += 1.1
        return got + [await call(gate), await call(gate)]
    assert asyncio.run(run()) == [want] * 4 + [200, 200]
    assert hardcount.asked == ["acme", "other", "acme"] and "acme" not in gate.failed


@pytest.mark.parametrize("answer", [SERVE, (503, {})])
def test_it_holds_no_more_than_it_needs(clock, answer):
    hardcount = Hardcount(*[answer] * 10000, SERVE)
    gate = make(hardcount)

    async def run():
        for i in range(10000):
            await call(gate, "c%d" % i)
        clock.now += 301
        await call(gate, "last")
    asyncio.run(run())
    assert list(gate.answers) == ["last"] and gate.asking == {} and gate.failed == {}


@pytest.mark.parametrize("settings", [
    {"url": None}, {"key": ""}, {"on_error": "maybe"}, {"unknown": "yes"},
])
def test_wrong_settings_stop_the_proxy(settings):
    with pytest.raises(Misconfigured):
        Gate(**{"url": "http://hardcount", "key": "k", **settings})


@pytest.fixture
def server():
    """A Hardcount on a port: server.answer is (status, body)."""
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            status, body = httpd.answer
            self.send_response(status)
            self.end_headers()
            self.wfile.write(json.dumps(body).encode())

        def log_message(self, *args):
            pass
    httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    httpd.url = "http://127.0.0.1:%d" % httpd.server_port
    yield httpd
    httpd.shutdown()


@pytest.mark.parametrize("answer, stops", [
    ((200, refused("no_customer")), False),
    ((503, {}), False),
    ((429, {}), False),
    ((401, {}), True),
    ((403, {}), True),
    ((404, {}), True),
    ((200, {"status": "ok"}), True),  # something else answers there
    ((200, SERVE), True),
])
def test_the_ask_at_start(server, answer, stops):
    server.answer = answer
    gate = Gate(server.url, "k")
    if stops:
        with pytest.raises(Misconfigured):
            gate.check()
    else:
        gate.check()


def test_no_hardcount_at_start_is_not_a_reason_to_stop(server):
    server.shutdown()
    server.server_close()
    Gate(server.url, "k").check()


def test_the_environment(server, monkeypatch):
    server.answer = (200, refused("no_customer"))
    for name, value in {"URL": server.url + "/", "INGEST_KEY": "k", "ON_ERROR": "refuse", "UNKNOWN_CUSTOMER": "serve", "LAST_ANSWER_SECONDS": "60"}.items():
        monkeypatch.setenv("HARDCOUNT_" + name, value)
    gate = hardcount_litellm.from_environment()
    assert (gate.url, gate.on_error, gate.unknown, gate.last_answer_seconds) == (server.url + "/v1/gate", "refuse", "serve", 60.0)
    for name in ("ON_ERROR", "UNKNOWN_CUSTOMER", "LAST_ANSWER_SECONDS"):
        monkeypatch.delenv("HARDCOUNT_" + name)
    gate = hardcount_litellm.from_environment()
    assert (gate.on_error, gate.unknown, gate.last_answer_seconds) == ("serve", "refuse", 300.0)
