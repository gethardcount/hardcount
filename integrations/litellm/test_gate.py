"""The gate's decisions, against a fake Hardcount in this process."""
import asyncio
import http.server
import json
import logging
import pathlib
import threading
import traceback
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
        return httpx.Response(status, content=body if isinstance(body, bytes) else json.dumps(body), headers={"location": "/login"} if status // 100 == 3 else {})


class Clock:
    """The gate's own clock. asyncio's goes on."""
    now = 1000.0

    def __call__(self):
        return self.now


@pytest.fixture
def clock():
    return Clock()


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
    (refused("no_plan"), "serve", 403),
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


@pytest.mark.parametrize("top_up_url, text", [
    ("", "Your prepaid credit is used up. Top up to continue."),
    ("https://acme.example/billing?tab=credit", "Your prepaid credit is used up. Top up at https://acme.example/billing?tab=credit."),
])
def test_the_refusal_at_zero_names_the_top_up_address(top_up_url, text):
    gate = make(Hardcount(ZERO), top_up_url=top_up_url)
    with pytest.raises(HTTPException) as err:
        asyncio.run(gate.decide("acme"))
    assert (err.value.status_code, err.value.detail) == (402, text)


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


ME, OTHER = {"user_api_key_end_user_id": "zero-me"}, {"user_api_key_end_user_id": "good"}
NONE = {"user_api_key_end_user_id": None}


# Where LiteLLM puts the customer depends on the path; a caller can fill the other place.
@pytest.mark.parametrize("call_type, kwargs, asked, want", [
    ("agenerate_content", {"metadata": ME}, {"zero-me"}, 402),
    ("agenerate_content_stream", {"metadata": ME}, {"zero-me"}, 402),
    ("agenerate_content", {"litellm_metadata": ME, "metadata": {}}, {"zero-me"}, 402),
    ("agenerate_content", {"litellm_metadata": ME, "metadata": OTHER}, None, 402),
    ("agenerate_content", {"metadata": ME, "litellm_metadata": OTHER}, None, 402),
    ("agenerate_content", {"litellm_metadata": NONE, "metadata": OTHER}, None, 403),
    ("agenerate_content", {"litellm_metadata": OTHER, "metadata": OTHER}, {"good"}, None),
    ("agenerate_content", {}, {""}, 403),
    ("agenerate_content", {"metadata": "text", "litellm_metadata": None}, {""}, 403),
    ("allm_passthrough_route", {}, {""}, 403),
    ("allm_passthrough_route", {"metadata": OTHER}, {"good"}, None),
    (None, {"retrieval_config": {}, "metadata": ME}, {"zero-me"}, 402),
    (None, {"retrieval_config": {}, "metadata": OTHER}, {"good"}, None),
    (None, {"ingest_options": {}, "metadata": ME}, {"zero-me"}, 402),
    (None, {"ingest_options": {}}, {""}, 403),
    (None, {"metadata": ME}, set(), None),  # a read, such as the list of batches
    ("acompletion", {"metadata": ME}, set(), None),  # asked about already
    ("acompletion", {"metadata": NONE}, set(), None),  # LiteLLM's own calls, such as a health check
    ("aretrieve_batch", {"metadata": ME}, set(), None),
])
def test_the_deployment_hook(call_type, kwargs, asked, want):
    def answer(request):
        customer = request.url.params.get("external_customer_id")
        seen.add(customer)
        return httpx.Response(200, json=refused("no_customer") if not customer else ZERO if customer.startswith("zero") else SERVE)
    seen = set()
    gate = Gate("http://hardcount", "k", transport=httpx.MockTransport(answer))
    enum = types.SimpleNamespace(value=call_type) if call_type else None
    if want is None:
        assert asyncio.run(gate.async_pre_call_deployment_hook(kwargs, enum)) is None
    else:
        with pytest.raises(HTTPException) as err:
            asyncio.run(gate.async_pre_call_deployment_hook(kwargs, enum))
        assert err.value.status_code == want
    assert asked is None or seen == asked


@pytest.mark.parametrize("says, kept", [
    (5, 5), (1, 1), (2.5, 2.5), ("3", 3),
    (0, 1), (-1, 1), (None, 1), ([], 1), ("soon", 1), (float("nan"), 1), (10**9, 5), (10**400, 1), (float("inf"), 5),
])
def test_an_answer_is_kept_for_1_to_5_seconds_as_the_server_says(clock, says, kept):
    hardcount = Hardcount({**SERVE, "ask_again_seconds": says}, ZERO)
    gate = make(hardcount, clock=clock)

    async def run():
        got = [await call(gate)]
        clock.now += kept - 0.1
        got.append(await call(gate))
        clock.now += 0.2
        got.append(await call(gate))
        return got
    assert asyncio.run(run()) == [200, 200, 402]
    assert len(hardcount.asked) == 2


def test_an_answer_with_no_time_to_keep_it_is_kept_a_second(clock):
    hardcount = Hardcount({"serve": True, "reason": "credit_left"})
    gate = make(hardcount, clock=clock)

    async def run():
        await call(gate)
        clock.now += 0.9
        await call(gate)
        assert len(hardcount.asked) == 1
        clock.now += 0.2
        await call(gate)
    asyncio.run(run())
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
    gate = make(Hardcount(*([last] if last else []), failure), on_error=on_error, last_answer_seconds=300, clock=clock)

    async def run():
        if last:
            await call(gate)
            clock.now += age
        return await call(gate)
    assert asyncio.run(run()) == want


@pytest.mark.parametrize("answer", [
    (400, {}), (401, {}), (403, {}), (404, {}), (414, b""), (422, {}), (201, SERVE), (204, b""),
    (301, b""), (302, b""), (307, b""), (308, b"Moved"),  # not followed
    (200, b"<!doctype html>"), (200, b"text"), (200, b""), (200, b"\xff\xfe"), (200, []), (200, {}), (200, {"serve": "yes"}), (200, {"serve": 1}),
    httpx.UnsupportedProtocol("no http://"), httpx.LocalProtocolError("illegal header"), httpx.DecodingError("not gzip"),
])
def test_an_answer_that_is_not_the_gates_never_serves(clock, answer):
    gate = make(Hardcount(SERVE, answer), on_error="serve", unknown="serve", clock=clock)

    async def run():
        got = [await call(gate)]
        clock.now += 6
        return got + [await call(gate), await call(gate, "other")]
    assert asyncio.run(run()) == [200, 503, 503]


def test_a_fault_of_the_plugin_never_serves(clock, caplog):
    gate = make(Hardcount(SERVE, TypeError("a bug")), on_error="serve", unknown="serve", clock=clock)

    async def run():
        got = [await call(gate)]
        clock.now += 6
        return got + [await call(gate), await call(gate)]
    assert asyncio.run(run()) == [200, 503, 503]
    assert [(r.levelname, "fault of the plugin" in r.message, r.exc_info[0]) for r in caplog.records if r.name == "hardcount"] == [("ERROR", True, TypeError)]


# One line a second for each kind, saying what happened to which customer.
@pytest.mark.parametrize("failure, level, text", [
    ((503, {}), "WARNING", "no answer about customer 'c0': HTTP 503"),
    ((401, b"revoked"), "ERROR", "the ask about customer 'c0' failed: HTTP 401, not an answer of Hardcount's gate. The call is refused"),
])
def test_what_is_logged_in_a_second(clock, caplog, failure, level, text):
    gate = make(Hardcount(failure), clock=clock)

    async def run(first, calls):
        for i in range(first, first + calls):
            await call(gate, "c%d" % i)
            await call(gate, "c%d" % i)
    asyncio.run(run(0, 100))
    lines = [(r.levelname, r.message) for r in caplog.records if r.name == "hardcount"]
    assert len(lines) == 1 and lines[0][0] == level and text in lines[0][1]
    clock.now += 1.1
    gate.client = None  # of the loop that ended
    asyncio.run(run(100, 1))
    assert len([r for r in caplog.records if r.name == "hardcount"]) == 2


def test_an_ask_that_takes_too_long_is_no_answer(monkeypatch):
    monkeypatch.setattr(hardcount_litellm, "TIMEOUT", 0.05)
    assert statuses(make(Hardcount(SERVE, wait=5), on_error="refuse"), "acme") == [503]


@pytest.mark.parametrize("failure, want", [((503, {}), 200), ((401, {}), 503)])
def test_a_failed_ask_is_not_made_again_for_a_second(clock, failure, want):
    hardcount = Hardcount(failure, failure, SERVE)
    gate = make(hardcount, on_error="serve", clock=clock)

    async def run():
        got = [await call(gate) for _ in range(3)] + [await call(gate, "other")]
        clock.now += 1.1
        return got + [await call(gate), await call(gate)]
    assert asyncio.run(run()) == [want] * 4 + [200, 200]
    assert hardcount.asked == ["acme", "other", "acme"] and "acme" not in gate.failed


@pytest.mark.parametrize("answer, kind", [(SERVE, "answers"), ((503, {}), "failed")])
def test_it_holds_the_newest_customers_only(clock, answer, kind):
    gate = make(Hardcount(answer), held=3, clock=clock)

    async def run():
        for customer in ("a", "b", "c"):
            await call(gate, customer)
        clock.now += 6
        for customer in ("a", "d"):  # a is asked about again: b is now the oldest
            await call(gate, customer)
    asyncio.run(run())
    assert list(getattr(gate, kind)) == ["c", "a", "d"] and gate.asking == {}


def test_a_name_no_customer_can_have_is_not_asked_about():
    hardcount = Hardcount(SERVE)
    gate = make(hardcount)
    assert statuses(gate, "a" * 256, "é" * 256, "\ud800", "é" * 255) == [403, 403, 403, 200]
    assert hardcount.asked == ["é" * 255]
    assert statuses(make(hardcount, unknown="serve"), "a" * 256) == [403]


def test_a_name_is_asked_about_as_it_is():
    """The server trims it, as it does when the usage comes."""
    hardcount = Hardcount(SERVE)
    statuses(make(hardcount), " acme ", "acme", "acme\t")
    assert hardcount.asked == [" acme ", "acme", "acme\t"]


@pytest.mark.parametrize("settings", [
    {"url": None}, {"key": ""}, {"on_error": "maybe"}, {"unknown": "yes"},
    {"last_answer_seconds": "abc"}, {"last_answer_seconds": "nan"}, {"last_answer_seconds": "inf"}, {"last_answer_seconds": "-1"}, {"last_answer_seconds": "3601"},
    {"last_answer_seconds": ""}, {"last_answer_seconds": "0.5"},
    {"top_up_url": "acme.example/billing"}, {"top_up_url": "https://"}, {"top_up_url": " "}, {"top_up_url": "javascript:alert(1)"},
    {"top_up_url": "https://acme.example/a b"}, {"top_up_url": "https://acme.example/\n"}, {"top_up_url": "https://acmé.example"},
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
            if status // 100 == 3:
                self.send_header("location", httpd.url + "/elsewhere")
            self.end_headers()
            self.wfile.write(body if isinstance(body, bytes) else json.dumps(body).encode())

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
    ((200, b"<!doctype html>"), True),
    ((200, b""), True),
    ((301, b""), True),
    ((308, b""), True),
    ((200, SERVE), True),
    ((200, {"serve": True, "reason": "no_customer"}), True),
])
def test_the_ask_at_start(server, answer, stops):
    server.answer = answer
    gate = Gate(server.url, "k")
    if stops:
        with pytest.raises(Misconfigured):
            gate.check()
    else:
        gate.check()


@pytest.mark.parametrize("url, key", [
    ("hardcount.example.com", "k"),  # no http://
    ("ftp://hardcount.example.com", "k"),
    ("http://hardcount.example.com:port", "k"),
])
def test_a_url_that_cannot_be_sent_stops_the_proxy(url, key):
    with pytest.raises(Misconfigured):
        Gate(url, key).check()


MARK = "hc_ingest_test_MARK"


@pytest.mark.parametrize("key", [
    MARK + "\n", "\n" + MARK, MARK + " ", "“" + MARK + "”", MARK + "\r", MARK + "\0", "é" + MARK,
    "hc_ingest_test_…",  # as the docs write it
])
def test_a_badly_formed_key_stops_the_proxy_and_is_not_shown(key):
    with pytest.raises(Misconfigured) as err:  # also with nothing listening
        Gate("http://127.0.0.1:9", key)
    shown = "".join(traceback.format_exception(err.value))
    assert "HARDCOUNT_INGEST_KEY" in shown and "MARK" not in shown and "…" not in shown


@pytest.mark.parametrize("answer", [
    httpx.LocalProtocolError("Illegal header value b'Bearer %s'" % MARK), httpx.ConnectError(MARK), UnicodeEncodeError("ascii", MARK, 0, 1, MARK),
    httpx.DecodingError(MARK), (200, MARK.encode()), (401, MARK.encode()), (503, MARK.encode()), (301, MARK.encode()),
])
def test_the_key_is_in_no_log_line(caplog, answer):
    caplog.set_level(logging.DEBUG)
    gate = Gate("http://hardcount", MARK, transport=httpx.MockTransport(Hardcount(answer)))
    statuses(gate, "acme")
    text = "\n".join(logging.Formatter().format(r) for r in caplog.records)
    assert "customer 'acme'" in text and MARK not in text


@pytest.mark.parametrize("error", [
    httpx.LocalProtocolError("Illegal header value b'Bearer %s'" % MARK), httpx.ConnectError(MARK), UnicodeEncodeError("ascii", MARK, 0, 1, MARK), httpx.InvalidURL(MARK),
])
def test_an_error_of_the_request_is_named_and_not_shown(error):
    with pytest.raises((Misconfigured, hardcount_litellm.NoAnswer)) as err:
        with hardcount_litellm.connection():
            raise error
    shown = "".join(traceback.format_exception(err.value))
    assert type(error).__name__ in shown and MARK not in shown


@pytest.mark.parametrize("answer", [(200, MARK.encode()), (401, MARK.encode()), (301, MARK.encode())])
def test_the_key_is_not_in_what_stops_the_proxy(server, answer):
    server.answer = answer
    with pytest.raises(Misconfigured) as err:
        Gate(server.url, MARK).check()
    assert MARK not in "".join(traceback.format_exception(err.value))


def test_no_hardcount_at_start_is_not_a_reason_to_stop(server):
    server.shutdown()
    server.server_close()
    Gate(server.url, "k").check()


def test_the_environment(server, monkeypatch):
    server.answer = (200, refused("no_customer"))
    for name, value in {"URL": server.url + "/", "INGEST_KEY": "k", "ON_ERROR": "refuse", "UNKNOWN_CUSTOMER": "serve", "LAST_ANSWER_SECONDS": "60",
                        "TOP_UP_URL": "https://acme.example/billing"}.items():
        monkeypatch.setenv("HARDCOUNT_" + name, value)
    gate = hardcount_litellm.from_environment()
    assert (gate.url, gate.on_error, gate.unknown, gate.last_answer_seconds) == (server.url + "/v1/gate", "refuse", "serve", 60)
    assert gate.refused["credit_used_up"][1].endswith("Top up at https://acme.example/billing.")
    for name in ("ON_ERROR", "UNKNOWN_CUSTOMER", "LAST_ANSWER_SECONDS", "TOP_UP_URL"):
        monkeypatch.delenv("HARDCOUNT_" + name)
    gate = hardcount_litellm.from_environment()
    assert (gate.on_error, gate.unknown, gate.last_answer_seconds) == ("serve", "refuse", 300)
    assert gate.refused == hardcount_litellm.REFUSED
