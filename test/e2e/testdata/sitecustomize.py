"""Sends the voice shell's calls to Telnyx to the test's carrier instead.

Python imports this by name as it starts. The shell and Patter both write
Telnyx's address into their code, so the requests are turned around on the way
out and everything before that runs as shipped. One that finds another way out
is stopped at the socket, so no test can reach the real Telnyx."""

import os
import sys
import urllib.request

CARRIER = os.environ.get("FACTOR_E2E_CARRIER")
TELNYX = "https://api.telnyx.com"

if CARRIER:
    import httpx

    def stay_here(event, args):
        if event == "socket.connect" and isinstance(args[1], tuple) and args[1][0] not in ("127.0.0.1", "::1"):
            raise PermissionError(f"the test's voice shell tried to reach {args[1]}")

    sys.addaudithook(stay_here)

    class Request(urllib.request.Request):
        def __init__(self, url, *args, **kwargs):
            super().__init__(url.replace(TELNYX, CARRIER), *args, **kwargs)

    urllib.request.Request = Request

    build = httpx.AsyncClient.build_request

    def build_request(self, *args, **kwargs):
        request = build(self, *args, **kwargs)
        if str(request.url).startswith(TELNYX):
            request.url = httpx.URL(str(request.url).replace(TELNYX, CARRIER))
        return request

    httpx.AsyncClient.build_request = build_request
