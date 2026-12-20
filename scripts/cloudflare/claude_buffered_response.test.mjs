// sudoapi: Buffered Claude origin response transport.

import assert from "node:assert/strict";
import {test} from "node:test";
import facade from "./claude_buffered_response.mjs";

const encoder = new TextEncoder();
const makeFrame = (value) => JSON.stringify(value) + "\n";
const wrap = (chunks, cancel) => new Response(new ReadableStream({
  pull(controller) {
    if (!chunks.length) controller.close();
    else controller.enqueue(encoder.encode(chunks.shift()));
  },
  cancel,
}), {headers: {"content-type": "application/x-sudorouter-buffered-response"}});
const request = () => new Request("https://fixture.invalid/v1/messages", {
  method: "POST", headers: {authorization: "Bearer synthetic"}, body: '{"stream":false}',
});
const responder = (fetch) => ({ORIGIN: {fetch}, SUDOROUTER_BUFFERED_ORIGIN_TRANSPORT_TOKEN: "fixture-private"});

test("preserve final retry status, headers, payload, and original request", async () => {
  const result = await facade.fetch(request(), responder(async (origin) => {
    assert.equal(origin.headers.get("authorization"), "Bearer synthetic");
    assert.equal(origin.headers.get("x-sudorouter-response-transport"), "buffered-v1");
    assert.equal(origin.headers.get("x-sudorouter-transport-authorization"), "fixture-private");
    assert.equal(await origin.text(), '{"stream":false}');
    const progress = makeFrame({type: "progress"});
    const terminal = makeFrame({type: "response", status: 429, headers: [
      ["content-type", "application/json"], ["retry-after", "7"], ["request-id", "synthetic-id"],
    ]});
    return wrap([progress.slice(0, 5), progress.slice(5) + terminal.slice(0, 9),
      terminal.slice(9) + '{"error":', '{"type":"rate_limit_error"}}']);
  }));
  assert.equal(result.status, 429);
  assert.equal(result.headers.get("retry-after"), "7");
  assert.equal(result.headers.get("request-id"), "synthetic-id");
  assert.equal(await result.text(), '{"error":{"type":"rate_limit_error"}}');
});

test("preserve streaming response without decoding it", async () => {
  const streamed = new Response("event: message_start\n\n", {headers: {"content-type": "text/event-stream"}});
  assert.equal(await facade.fetch(request(), responder(async () => streamed)), streamed);
});

test("strip caller-provided transport authorization outside the negotiated route", async () => {
  const other = new Request("https://fixture.invalid/v1/models", {headers: {
    "x-sudorouter-response-transport": "buffered-v1",
    "x-sudorouter-transport-authorization": "caller-value",
  }});
  const result = await facade.fetch(other, responder(async (origin) => {
    assert.equal(origin.headers.has("x-sudorouter-response-transport"), false);
    assert.equal(origin.headers.has("x-sudorouter-transport-authorization"), false);
    assert.equal(origin.redirect, "manual");
    return Response.json({object: "list", data: []});
  }));
  assert.deepEqual(await result.json(), {object: "list", data: []});
});

test("a failed origin connection is not replayed by the edge", async () => {
  let attempts = 0;
  const result = await facade.fetch(request(), responder(async () => {
    attempts++;
    throw new Error("synthetic connection reset");
  }));
  assert.equal(result.status, 502);
  assert.equal(attempts, 1);
});

test("missing terminal status remains an error", async () => {
  const result = await facade.fetch(request(), responder(async () => wrap([makeFrame({type: "progress"})])));
  assert.equal(result.status, 502);
  assert.equal((await result.json()).error.type, "buffered_transport_failed");
});

test("a truncated body remains a failed read after its terminal status", async () => {
  const terminal = makeFrame({type: "response", status: 200, headers: [["Content-Length", "10"]]});
  const result = await facade.fetch(request(), responder(async () => wrap([terminal + "abc"])));
  assert.equal(result.status, 200);
  await assert.rejects(result.text(), /truncated origin response body/);
});

test("cancel the origin body when the downstream consumer disconnects", async () => {
  let cancelled = false;
  const terminal = makeFrame({type: "response", status: 200, headers: []});
  const chunk = await facade.fetch(request(), responder(async () => new Response(new ReadableStream({
    start(controller) { controller.enqueue(encoder.encode(terminal)); },
    cancel() { cancelled = true; },
  }), {headers: {"content-type": "application/x-sudorouter-buffered-response"}})));
  await chunk.body.cancel("downstream disconnected");
  assert.equal(cancelled, true);
});
