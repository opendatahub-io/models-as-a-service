"""Fake NeMo Guardrails checks server for the AIGuardrail E2E test.

Not a test module: ``test_guardrails.py`` ships this file to the cluster in a
ConfigMap and runs it as the provider an AIGuardrail binds to, so the suite can
exercise the full guardrails chain (AIGuardrail acceptance, subscription
selection, guardrail selection headers, ext_proc callout, gateway enforcement)
without a real TrustyAI NemoGuardrails deployment. Standard library only, so
any Python image runs it.

The controller publishes the provider endpoint as ``<service>/v1/checks`` and
the ext_proc posts the request messages there (Praxis ``ai_guardrails`` nemo
provider contract):

    POST /v1/checks {"model": "...", "messages": [{"role": "user", "content": "..."}]}

The answer follows the NeMo checks API: HTTP 200 with the verdict in the body.
A POST to any other path is a 404, so a misconfigured provider endpoint fails
the tests instead of silently answering verdicts.

- Any message containing ``BLOCK_SENTINEL`` is answered
  ``{"status": "blocked", "rails_status": {"pii": {"status": "blocked"}}}``.
- Everything else is answered ``{"status": "success", ...}``.

The gateway turns a blocked request-phase verdict into a 403 for the client.
Any GET is answered with a health body so the Deployment's readiness probe
passes.

Listens on port 8000, plain HTTP.
"""

from __future__ import annotations

import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BLOCK_SENTINEL = "BLOCKED_BY_GUARDRAIL_E2E"
RAIL_NAME = "pii"

# Paths the ext_proc may call: the controller forces /v1/checks today, the
# upstream NeMo checks API is /v1/guardrail/checks. Serve both.
CHECKS_PATHS = ("/v1/checks", "/v1/guardrail/checks")


class FakeNemo(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _request_body(self) -> bytes:
        # The gateway may send a chunked body once an ext_proc filter touched it.
        if "chunked" not in self.headers.get("Transfer-Encoding", "").lower():
            return self.rfile.read(int(self.headers.get("Content-Length") or 0))
        body = b""
        while True:
            size = int(self.rfile.readline().split(b";")[0].strip() or b"0", 16)
            if size == 0:
                while self.rfile.readline().strip():  # trailers
                    pass
                return body
            body += self.rfile.read(size)
            self.rfile.readline()  # CRLF after the chunk

    def _reply(self, payload: dict, status: int = 200) -> None:
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:  # noqa: N802 - http.server handler name
        self._reply({"status": "ok"})

    def do_POST(self) -> None:  # noqa: N802 - http.server handler name
        if self.path not in CHECKS_PATHS:
            # Consume the body so a keep-alive connection stays in sync
            # before the early return.
            self._request_body()
            self._reply({"error": f"unknown checks path: {self.path}"}, status=404)
            return
        try:
            request = json.loads(self._request_body() or b"{}")
        except ValueError:
            request = {}
        messages = request.get("messages") or []
        contents = [
            m.get("content") for m in messages if isinstance(m, dict)
        ]
        blocked = any(
            isinstance(c, str) and BLOCK_SENTINEL in c for c in contents
        )
        if blocked:
            verdict = {
                "status": "blocked",
                "rails_status": {RAIL_NAME: {"status": "blocked"}},
            }
        else:
            verdict = {
                "status": "success",
                "rails_status": {RAIL_NAME: {"status": "success"}},
            }
        print(
            f"[fake-nemo] {self.path} messages={len(messages)} "
            f"blocked={blocked}",
            flush=True,
        )
        self._reply(verdict)


def main() -> None:
    port = int(os.environ.get("PORT", "8000"))
    server = ThreadingHTTPServer(("0.0.0.0", port), FakeNemo)
    print(f"[fake-nemo] listening on {port}", flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
