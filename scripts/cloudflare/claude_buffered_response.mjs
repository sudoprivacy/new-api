// sudoapi: Buffered Claude origin response transport.

const transportType = "application/x-sudorouter-buffered-response";
const headerLimit = 16 * 1024;
const transportHeader = "X-Sudorouter-Response-Transport";
const authorizationHeader = "X-Sudorouter-Transport-Authorization";

function transportFailed() {
  return Response.json({type: "error", error: {
    type: "buffered_transport_failed", message: "Origin response unavailable.",
  }}, {status: 502, headers: {"cache-control": "no-store"}});
}

export default {
  async fetch(request, env) {
    const originRequest = new Request(request, {redirect: "manual"});
    originRequest.headers.delete(transportHeader);
    originRequest.headers.delete(authorizationHeader);
    const token = env.SUDOROUTER_BUFFERED_ORIGIN_TRANSPORT_TOKEN;
    const negotiated = token && request.method === "POST" && new URL(request.url).pathname === "/v1/messages";
    if (negotiated) {
      originRequest.headers.set(transportHeader, "buffered-v1");
      originRequest.headers.set(authorizationHeader, token);
    }

    let origin;
    try {
      origin = env.ORIGIN ? await env.ORIGIN.fetch(originRequest) : await fetch(originRequest);
    } catch {
      return transportFailed();
    }
    if (!negotiated || origin.status !== 200 || origin.headers.get("content-type") !== transportType) return origin;
    if (!origin.body) return transportFailed();

    const reader = origin.body.getReader();
    const frame = new Uint8Array(headerLimit);
    const decoder = new TextDecoder("utf-8", {fatal: true});
    let length = 0;
    try {
      for (;;) {
        const {done, value} = await reader.read();
        if (done) throw new Error("missing response frame");
        let start = 0;
        while (start < value.length) {
          const newline = value.indexOf(10, start);
          const end = newline < 0 ? value.length : newline;
          const part = value.subarray(start, end);
          if (length + part.length > frame.length) throw new Error("oversized response frame");
          frame.set(part, length);
          length += part.length;
          if (newline < 0) break;
          start = newline + 1;
          const data = JSON.parse(decoder.decode(frame.subarray(0, length)));
          length = 0;
          if (data.type === "progress") continue;
          if (data.type !== "response" || !Number.isInteger(data.status) ||
              data.status < 200 || data.status > 599 || !Array.isArray(data.headers)) {
            throw new Error("invalid response frame");
          }
          const headers = new Headers(data.headers);
          if (headers.has("transfer-encoding") || headers.has("connection")) {
            throw new Error("invalid transport headers");
          }
          headers.set("cache-control", "no-store");
          if (data.status === 204 || data.status === 205 || data.status === 304) {
            await reader.cancel();
            return new Response(null, {status: data.status, headers});
          }
          const remaining = value.subarray(start);
          const size = headers.get("content-length");
          const expected = size === null ? null : Number(size);
          if (expected !== null && (!/^[0-9]+$/.test(size) || !Number.isSafeInteger(expected) || remaining.length > expected)) {
            throw new Error("invalid origin body length");
          }
          let delivered = remaining.length;
          const body = new ReadableStream({
            start(controller) {
              if (remaining.length) controller.enqueue(remaining);
            },
            async pull(controller) {
              const {done, value} = await reader.read();
              if (done) {
                if (expected !== null && delivered !== expected) throw new Error("truncated origin response body");
                controller.close();
                return;
              }
              delivered += value.length;
              if (expected !== null && delivered > expected) {
                await reader.cancel();
                throw new Error("origin sent more than the declared response body");
              }
              controller.enqueue(value);
            },
            cancel(reason) {
              return reader.cancel(reason);
            },
          });
          return new Response(body, {status: data.status, headers, encodeBody: "manual"});
        }
      }
    } catch {
      await reader.cancel().catch(() => {});
      return transportFailed();
    }
  },
};
