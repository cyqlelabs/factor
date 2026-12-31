#!/usr/bin/env python3
"""Factor's voice shell.

This is the only Patter-facing surface in the whole phone channel. It is
written to disk by Factor on start and run in a private virtualenv; everything
it needs arrives as one JSON line on stdin, so no secret is visible in argv or
in the environment.

What it does:

  * hands each call Patter answers or places to a Conversation (phonecall.py),
    which hears and answers it through Factor's bridge on loopback;
  * enforces the inbound allowlist and the maximum call length by hanging the
    call up at the carrier;
  * exposes a tiny control API (GET /health, POST /call) for Factor;
  * forwards call-started and call-ended events back to the bridge, so a call
    Factor placed can report its outcome into the conversation that asked for
    it.

Everything Patter-specific is confined to build_tts, guard_calls and main();
the rest is standard library.
"""

from __future__ import annotations

import asyncio
import base64
import dataclasses
import functools
import importlib
import inspect
import json
import os
import re
import sys
import threading
import time
import types
import urllib.error
import urllib.parse
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import phonecall

# Patter exports OpenTelemetry spans when PATTER_OTEL_ENABLED is set. Factor
# switches it and every other reporting channel off when it spawns this shell
# (childproc.NoTelemetry); this keeps a run started any other way the same.
os.environ.setdefault("PATTER_OTEL_ENABLED", "0")
os.environ.setdefault("OTEL_SDK_DISABLED", "true")
os.environ.setdefault("DO_NOT_TRACK", "1")
os.environ.setdefault("ORT_DISABLE_TELEMETRY", "1")  # the voice detector runs on onnxruntime

# ---------------------------------------------------------------- configuration


def load_config() -> dict:
    # Not the environment: the configuration carries this boot's bridge token,
    # and an environment is one read of /proc/<pid>/environ away for any
    # process of the same user.
    if sys.stdin is None or sys.stdin.isatty():
        die("no configuration on stdin; the voice shell is started by Factor, not by hand")
    raw = sys.stdin.readline()
    if not raw.strip():
        die("no configuration on stdin; the voice shell is started by Factor, not by hand")
    try:
        return json.loads(raw)
    except ValueError as exc:
        die(f"the configuration on stdin is not valid JSON: {exc}")


def log(message: str, **fields: object) -> None:
    extra = " ".join(f"{k}={v}" for k, v in fields.items())
    line = f"{time.strftime('%Y/%m/%d %H:%M:%S')} [voiceshell] {message}"
    if extra:
        line += f" {extra}"
    print(line, file=sys.stderr, flush=True)


def die(message: str) -> None:
    log("fatal: " + message)
    raise SystemExit(2)


CFG = load_config()

BRIDGE_URL = CFG["bridge_url"].rstrip("/")
BRIDGE_TOKEN = CFG["bridge_token"]
CARRIER = CFG["carrier"]
ALLOW_FROM = CFG.get("allow_from") or []
ALLOW_CALL_TO = CFG.get("allow_call_to") or []
ANSWER_CALLS = CFG.get("answer_calls", True)
MAX_CALL_SECONDS = int(CFG.get("max_call_seconds") or 900)
RING_TIMEOUT = 25
CLOCK_BEHIND_S = 60  # how slow this machine's clock may be

# ------------------------------------------------------------ bridge callbacks


def post_json(url: str, payload: dict, timeout: float = 10.0) -> dict:
    body = json.dumps(payload).encode()
    request = urllib.request.Request(url, data=body, method="POST")
    request.add_header("Content-Type", "application/json")
    request.add_header("Authorization", "Bearer " + BRIDGE_TOKEN)
    with urllib.request.urlopen(request, timeout=timeout) as response:
        raw = response.read().decode() or "{}"
    try:
        return json.loads(raw)
    except ValueError:
        return {}


def notify(payload: dict) -> None:
    """Tell Factor about a call lifecycle change. Never raises: a bridge that
    is briefly unreachable must not tear down a live call."""
    try:
        post_json(BRIDGE_URL + "/internal/call-event", payload)
    except Exception as exc:  # noqa: BLE001 - best effort by design
        log("could not reach the bridge", event=payload.get("event"), error=repr(exc))


# ------------------------------------------------------------- carrier control


TELNYX_API = "https://api.telnyx.com"


def telnyx_request(path: str, payload: dict | None = None, method: str = "POST"):
    """Build an authenticated Telnyx REST request. A payload of None sends no
    body, which is what the reads want."""
    data = None if payload is None else json.dumps(payload).encode()
    request = urllib.request.Request(TELNYX_API + path, data=data, method=method)
    request.add_header("Authorization", "Bearer " + CARRIER.get("api_key", ""))
    if data is not None:
        request.add_header("Content-Type", "application/json")
    return request


def twilio_hangup_request(call_sid: str):
    account = urllib.parse.quote(CARRIER["account_sid"], safe="")
    url = f"https://api.twilio.com/2010-04-01/Accounts/{account}/Calls/{urllib.parse.quote(call_sid, safe='')}.json"
    request = urllib.request.Request(
        url, data=urllib.parse.urlencode({"Status": "completed"}).encode(), method="POST")
    credentials = f"{CARRIER['account_sid']}:{CARRIER['auth_token']}".encode()
    request.add_header("Authorization", "Basic " + base64.b64encode(credentials).decode())
    request.add_header("Content-Type", "application/x-www-form-urlencoded")
    return request


def carrier_hangup(call_sid: str) -> None:
    """End a call at the carrier.

    Used once Factor has said goodbye, for callers who are not allowed to reach
    it, and for calls that have run past max_call_minutes. Patter exposes no hook
    for any of them, so the carrier's own API is the lever. call_sid is Patter's
    call id, which is the Call SID on Twilio and the call control id on Telnyx; a
    mismatch is logged rather than raised, since none of them is worth dropping a
    live call over."""
    if not call_sid:
        return
    name = CARRIER.get("name")
    if name == "twilio":
        request = twilio_hangup_request(call_sid)
    elif name == "telnyx":
        request = telnyx_request(
            f"/v2/calls/{urllib.parse.quote(call_sid, safe='')}/actions/hangup", {})
    else:
        log("cannot hang up: this shell does not speak the configured carrier", carrier=name)
        return
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            response.read()
    except Exception as exc:  # noqa: BLE001
        log("carrier hangup failed", call=call_sid, error=repr(exc))


def telnyx_number(number: str) -> dict:
    """Telnyx's own record of a number. Its settings are addressed by the id in
    here: asked for by the number itself, Telnyx answers 404."""
    query = urllib.parse.urlencode({"filter[phone_number]": number})
    with urllib.request.urlopen(
        telnyx_request(f"/v2/phone_numbers?{query}", method="GET"), timeout=10
    ) as response:
        found = json.loads(response.read() or b"{}").get("data") or []
    for entry in found:
        if entry.get("phone_number") == number:
            return entry
    raise LookupError(f"{number} is not on this telnyx account")


def bind_telnyx_number() -> None:
    """Attach the number to the Call Control Application.

    Patter does this for Twilio on every start and for Telnyx never, so Factor
    does it: a number that answers to no application rings nowhere."""
    app = CARRIER.get("connection_id", "")
    try:
        entry = telnyx_number(CARRIER.get("phone_number", ""))
        if entry.get("connection_id") == app:
            return
        with urllib.request.urlopen(
            telnyx_request(f"/v2/phone_numbers/{entry['id']}/voice",
                           {"connection_id": app}, method="PATCH"),
            timeout=10,
        ) as response:
            response.read()
    except Exception as exc:  # noqa: BLE001
        # Not fatal: the shell can still place calls and answer once the number
        # is assigned in the portal.
        log("could not attach the number to the telnyx application", error=repr(exc))
        return
    log("number attached to the telnyx application", number=entry["phone_number"])


def point_telnyx_webhook(url: str) -> None:
    """Point the Call Control Application at this shell.

    Telnyx keeps the webhook URL on the application rather than on the number,
    and Patter only auto-configures Twilio — so nothing else would ever tell
    the carrier where a freshly-tunnelled shell is answering."""
    app = urllib.parse.quote(CARRIER.get("connection_id", ""), safe="")
    path = f"/v2/call_control_applications/{app}"
    try:
        with urllib.request.urlopen(telnyx_request(path, method="GET"), timeout=10) as response:
            current = json.loads(response.read() or b"{}").get("data") or {}
    except Exception as exc:  # noqa: BLE001
        log("could not read the telnyx call control application", error=repr(exc))
        return
    if current.get("webhook_event_url") == url:
        return
    try:
        with urllib.request.urlopen(
            # Telnyx requires the name on every update, so it is read back and
            # sent unchanged rather than invented here.
            telnyx_request(path, {
                "application_name": current.get("application_name") or "Factor",
                "webhook_event_url": url,
            }, method="PATCH"),
            timeout=10,
        ) as response:
            response.read()
    except Exception as exc:  # noqa: BLE001
        log("could not point the telnyx webhook at this shell", url=url, error=repr(exc))
        return
    log("telnyx webhook set", url=url)


async def register_telnyx_webhook(phone) -> None:
    """Wait for the public hostname, then hand it to the carrier.

    tunnel_ready resolves as soon as the hostname is known — immediately for a
    static webhook_url, once cloudflared answers for a quick tunnel — which is
    exactly when the carrier can be told where to knock."""
    ready = getattr(phone, "tunnel_ready", None)
    if ready is None:
        log("this patter release exposes no tunnel_ready; set the telnyx webhook by hand")
        return
    try:
        hostname = await ready
    except Exception as exc:  # noqa: BLE001
        log("the tunnel never came up; leaving the telnyx webhook alone", error=repr(exc))
        return
    host = public_host(str(hostname))
    if ANSWER_CALLS:
        await asyncio.to_thread(bind_telnyx_number)
    await asyncio.to_thread(point_telnyx_webhook, f"https://{host}/webhooks/telnyx/voice")


def leave_twilio_number_alone() -> None:
    """Keep Patter from pointing the number at this shell, which it does on
    every start: here the number rings on another machine."""
    from getpatter.providers.twilio_adapter import TwilioAdapter

    async def configure_number(self, number: str, webhook_url: str) -> None:
        log("leaving the number to the machine that answers it", number=number)

    take_over(TwilioAdapter, "configure_number", configure_number)


def public_host(url: str) -> str:
    """The bare hostname of a public address. Patter puts its own scheme in
    front, so an address that brings one sends the carrier's audio nowhere."""
    return url.split("://", 1)[-1].strip("/")


# The RFC 8410 header that turns a bare Ed25519 public key into its DER form.
_ED25519_DER = bytes.fromhex("302a300506032b6570032100")


def telnyx_public_key(key: str) -> str:
    """Telnyx hands out the bare 32 bytes. Patter loads only the DER form, and
    calls every webhook badly signed when it is given the other."""
    try:
        raw = base64.b64decode(key, validate=True)
    except ValueError:
        die("channels.phone.telnyx_public_key is not a Telnyx public key; copy it from Auth → API Keys")
    return base64.b64encode(_ED25519_DER + raw).decode() if len(raw) == 32 else key


def caller_allowed(number: str) -> bool:
    return "*" in ALLOW_FROM or number in ALLOW_FROM


def callee_allowed(number: str) -> bool:
    return number in ALLOW_CALL_TO


# ------------------------------------------------------------- provider wiring


def build(factory, **kwargs):
    """Construct a provider, passing only the keyword arguments it accepts.

    Patter is young and its adapters gain and lose keywords between releases;
    dropping an unknown one costs a default, while passing it would take the
    whole channel down."""
    try:
        return factory(**kwargs)
    except TypeError:
        try:
            accepted = set(inspect.signature(factory).parameters)
        except (TypeError, ValueError):
            raise
        pruned = {k: v for k, v in kwargs.items() if k in accepted}
        dropped = sorted(set(kwargs) - set(pruned))
        if dropped:
            log("provider does not accept some settings; using its defaults",
                provider=getattr(factory, "__qualname__", str(factory)), dropped=",".join(dropped))
        return factory(**pruned)


# Attribute names Patter's REST adapters might keep their endpoint under. The
# documented constructors take no base_url, so pointing Whisper/OpenAI-TTS at a
# local server means reaching for the attribute — done here, loudly, rather
# than by forking the SDK.
_BASE_URL_ATTRS = ("base_url", "_base_url", "api_base", "_api_base", "endpoint", "_endpoint")

# Where each adapter keeps its endpoint when it keeps it nowhere else: as of
# getpatter 0.6.2 both REST speech adapters post to a module-level constant and
# hold no endpoint on the instance at all, so the last resort is to rebind the
# constant. The provider reads it out of module globals on every request, which
# is what makes this work rather than merely typecheck.
_URL_CONSTANTS = {
    "tts": ("getpatter.providers.openai_tts", "OPENAI_TTS_URL", "/audio/speech"),
}


def build_local(factory, base_url: str, what: str, **kwargs):
    """Construct a speech provider aimed at a local OpenAI-compatible server.

    Three strategies, weakest binding last: a constructor that accepts base_url
    (which a future Patter release may well), an endpoint attribute on the
    instance, and finally the module constant the adapter posts to."""
    try:
        return factory(base_url=base_url, **kwargs)
    except TypeError:
        pass
    provider = build(factory, **kwargs)
    for attr in _BASE_URL_ATTRS:
        if hasattr(provider, attr):
            setattr(provider, attr, base_url)
            log("local audio server wired", stage=what, base_url=base_url, via=attr)
            return provider

    module_name, constant, path = _URL_CONSTANTS[what]
    try:
        module = importlib.import_module(module_name)
    except ImportError:
        module = None
    if module is not None and hasattr(module, constant):
        setattr(module, constant, base_url + path)
        log("local audio server wired", stage=what, base_url=base_url, via=f"{module_name}.{constant}")
        return provider

    die(
        f"this Patter release exposes no endpoint override on its {what} adapter, so the local "
        f"tier cannot be wired ({base_url}). Point channels.phone.{what}.provider at a cloud "
        f"provider, or keep local_audio_fallback on so Factor degrades instead of failing calls."
    )


def build_tts():
    tts = CFG["tts"]
    provider = tts.get("provider")
    if provider == "elevenlabs":
        from getpatter import ElevenLabsWebSocketTTS

        # Each factory emits what its carrier negotiates — mu-law at 8 kHz for
        # Twilio, linear PCM at 16 kHz for Telnyx. Matching it is what lets
        # Patter skip the transcode, worth roughly 50 ms per utterance.
        wanted = "for_telnyx" if CARRIER.get("name") == "telnyx" else "for_twilio"
        factory = getattr(ElevenLabsWebSocketTTS, wanted, ElevenLabsWebSocketTTS)
        return build(factory, api_key=tts.get("api_key"), voice_id=tts.get("voice") or None,
                     model_id=tts.get("model") or None)
    if provider == "local-openai":
        from getpatter.tts import openai as openai_tts

        # The rate stays at Patter's 16 kHz default: both carriers' senders
        # resample 16 kHz down to the phone band themselves, and handing them
        # 8 kHz instead is read as 16 kHz — audio at half speed, an octave low.
        return build_local(
            openai_tts.TTS, tts["base_url"], "tts",
            api_key=tts.get("api_key") or "local",
            model=tts.get("model") or None,
            voice=tts.get("voice") or None,
        )
    die(f"unknown tts provider {provider!r}")


def converse(*, agent, audio_sender, call_id, **_):
    """Run a call's conversation here. Patter builds one of its own handlers per
    call and drives it with the line's audio; this stands in for that."""
    # Patter goes on with a caller on_call_start turned away. Refusing here ends
    # their stream, whether or not the carrier obeyed the hangup.
    live = CALLS.get(call_id)
    if live is None:
        raise PermissionError(f"call {call_id} was turned away")
    # Where the voice already speaks the carrier's codec, the sender must not
    # encode it again.
    native = CFG["tts"].get("format") == "ulaw_8000"
    if native:
        audio_sender._input_is_mulaw_8k = True

    async def said(role: str, text: str) -> None:
        await on_transcript({"call_id": call_id, "role": role, "text": text})

    # Patter takes an opening line for a call it places and never says it.
    greeting = live["greeting"] or agent.first_message
    rendered = REHEARSED.get(greeting)
    live["talk"] = talk = phonecall.Conversation(
        sender=audio_sender,
        voice=phonecall.Rehearsed(agent.tts, greeting, rendered) if rendered else agent.tts,
        bytes_per_s=phonecall.LINE_RATE if native else phonecall.BYTES_PER_S,
        greeting=greeting,
        says_why=bool(live["greeting"]),
        picked_up=(ADMITTED.get(call_id) or {}).get("picked_up") or time.monotonic(),
        apology=CFG["apology"],
        vad=take_detector(),
        transcribe=lambda pcm: phonecall.transcribe(bridge_client(), BRIDGE_URL, BRIDGE_TOKEN, call_id, pcm),
        read_early=bool(CFG.get("read_early")),
        ask=lambda question, voices: phonecall.ask_agent(
            bridge_client(), BRIDGE_URL, BRIDGE_TOKEN, call_id, live["peer"], question, voices, talk.cut_short),
        hang_up=lambda: asyncio.to_thread(carrier_hangup, call_id),
        said=said,
        log=log,
    )
    return talk


# Opening lines as audio, by their words, the newest last.
REHEARSED: dict[str, asyncio.Task] = {}
REHEARSED_KEPT = 4


def rehearse(line: str) -> None:
    """Render the line a call will open with while the phone still rings."""
    known = REHEARSED.pop(line, None)
    if known is None or known.done() and not known.result():
        known = spawn(render(line))
    REHEARSED[line] = known
    while len(REHEARSED) > REHEARSED_KEPT:
        del REHEARSED[next(iter(REHEARSED))]


async def render(line: str) -> bytes:
    """A line as audio, or nothing where it could not be rendered: the call then
    tries for itself."""
    try:
        voice = build_tts()
        try:
            return b"".join([audio async for audio in voice.synthesize(line.strip())])
        finally:
            await voice.close()
    except Exception as exc:  # noqa: BLE001 - it costs the call a moment, not its voice
        log("could not render an opening line ahead of its call", error=repr(exc))
        return b""


# The next call's detector, since loading one takes a while on a slow machine.
SPARE_DETECTOR: list = []


def take_detector():
    return SPARE_DETECTOR.pop() if SPARE_DETECTOR else phonecall.detector()


def keep_detector() -> None:
    if not SPARE_DETECTOR:
        SPARE_DETECTOR.append(phonecall.detector())


def check_detector() -> None:
    """Load the voice detector once before any call needs it: a Python without
    it takes calls and hears nothing."""
    try:
        keep_detector()
    except ImportError as exc:
        die(f"this Python has no voice detector ({exc}); install Patter with its silero extra: "
            "pip install 'getpatter[silero]'")


@functools.cache
def bridge_client():
    """The connection to Factor, kept open between questions. A turn may think
    for as long as it needs, so an answer has no deadline; hanging up or talking
    over it closes the stream, which is what ends the turn."""
    import httpx  # Patter's own HTTP client

    return httpx.AsyncClient(trust_env=False, timeout=httpx.Timeout(30, read=None))


# ------------------------------------------------------------------ call state


class Calls:
    """Correlates Patter's call ids with the ids Factor was handed.

    phone.call() returns nothing, so an outbound call gets a local id up front
    and is matched to Patter's id when it connects."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.pending: dict[str, dict] = {}  # local id -> {"to", "at", "greeting"}
        self.live: dict[str, dict] = {}     # patter id -> {"local", "peer", "machine", "timer", "said", "greeting"}

    def expect(self, local_id: str, to: str, greeting: str) -> None:
        with self._lock:
            self.pending[local_id] = {"to": to, "at": time.time(), "greeting": greeting}

    def adopt(self, patter_id: str, caller: str, callee: str, direction: str) -> str:
        """Bind a connecting call to its local id (outbound) or to itself."""
        with self._lock:
            local_id, greeting = patter_id, ""
            if direction == "outbound":
                for candidate, info in list(self.pending.items()):
                    if info["to"] == callee:
                        local_id, greeting = candidate, info["greeting"]
                        del self.pending[candidate]
                        break
            self.live[patter_id] = {"local": local_id, "peer": callee if direction == "outbound" else caller,
                                    "machine": False, "timer": None, "said": [], "greeting": greeting}
            return local_id

    def get(self, patter_id: str) -> dict | None:
        with self._lock:
            return self.live.get(patter_id)

    def drop(self, patter_id: str) -> dict | None:
        with self._lock:
            return self.live.pop(patter_id, None)

    def give_up(self, local_id: str) -> dict | None:
        """Forget an outbound call that never connected."""
        with self._lock:
            return self.pending.pop(local_id, None)


CALLS = Calls()


# ------------------------------------------------------------- admitting calls


class Admitted:
    """The calls this shell knows to be real.

    Patter checks the carrier's signature on webhooks and checks nothing on the
    socket that carries a call's audio, where the caller's number is whatever
    the first frame says it is. That socket is public, so anyone who found the
    address could speak to the agent as its owner. A stream is therefore let in
    only for a call id the carrier announced in a signed webhook, or one it
    returned when this shell dialled.

    The direction is kept too, because Patter reports every call as inbound."""

    KEPT = 256

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._calls: dict[str, dict] = {}

    def add(self, call_id: str, direction: str, callee: str = "", **more) -> None:
        if not call_id:
            return
        with self._lock:
            known = self._calls.pop(call_id, {})
            self._calls[call_id] = {**known, "direction": direction, "callee": callee, **more}
            while len(self._calls) > self.KEPT:
                del self._calls[next(iter(self._calls))]

    def get(self, call_id: str) -> dict | None:
        with self._lock:
            return self._calls.get(call_id)


ADMITTED = Admitted()


def admit_signed_webhook(raw_body: bytes) -> None:
    """Remember the call a verified Telnyx webhook is about, and do for one this
    shell placed what Patter does not."""
    try:
        event = json.loads(raw_body)["data"]
        kind, payload = event.get("event_type"), event["payload"]
        call_id = payload.get("call_control_id", "")
        # Only the first webhook of a call says who placed it.
        if "direction" in payload:
            outbound = payload["direction"] == "outgoing"
            ADMITTED.add(call_id, "outbound" if outbound else "inbound", payload.get("to", ""))
        known = ADMITTED.get(call_id) or {}
        placed = known.get("direction") == "outbound"
    except (ValueError, KeyError, TypeError, AttributeError):
        return  # not about a call; Patter answers it
    if kind == "call.initiated" and not placed and caller_allowed(payload.get("from", "")):
        rehearse(CFG.get("first_message", ""))
    elif placed and kind == "call.answered":
        ADMITTED.add(call_id, "outbound", known["callee"], picked_up=known.get("picked_up") or time.monotonic())
        log("picked up", call=call_id, at=event.get("occurred_at"))
        spawn(asyncio.to_thread(stream_placed_call, call_id, payload.get("from", ""), payload.get("to", "")))
    elif placed and kind == "call.machine.greeting.ended" and payload.get("result") == "beep_detected":
        spawn(leave_message(call_id))


def stream_placed_call(call_id: str, caller: str, callee: str) -> None:
    """Have Telnyx stream a call this shell placed. Patter asks for the stream
    as it answers a call, and one it placed is not its to answer: whoever picked
    up heard nothing. A call that cannot be streamed is hung up, since silence
    is worse."""
    quoted = urllib.parse.quote(call_id, safe="")
    try:
        streams = ADMITTED.get(call_id)["stream_url"].rpartition("/")[0]
        request = telnyx_request(f"/v2/calls/{quoted}/actions/streaming_start", {
            "stream_url": f"{streams}/{quoted}?" + urllib.parse.urlencode({"caller": caller, "callee": callee}),
            "stream_track": "inbound_track",
            "stream_bidirectional_mode": "rtp",
            "stream_bidirectional_codec": "PCMU",
            "command_id": "stream",  # a webhook sent twice starts one stream
        })
        with urllib.request.urlopen(request, timeout=10) as response:
            response.read()
    except Exception as exc:  # noqa: BLE001 - whatever it is, the call is silent
        log("could not connect the audio of a call; hanging up", call=call_id, error=repr(exc))
        carrier_hangup(call_id)


class CallAudio:
    """An admitted call's socket, with the frames read to admit it put back."""

    def __init__(self, websocket, frames: list[str], encoding: str) -> None:
        self._websocket = websocket
        self._frames = frames
        self._alaw = encoding == "PCMA"

    def __getattr__(self, name: str):
        return getattr(self._websocket, name)

    async def accept(self) -> None:
        return  # accepted already, to read the first frames

    async def receive_text(self) -> str:
        raw = self._frames.pop(0) if self._frames else await self._websocket.receive_text()
        return alaw_to_ulaw(raw) if self._alaw else raw


def alaw_to_ulaw(raw: str) -> str:
    """Telnyx streams a call in the codec the phone network gave it, which
    outside North America is often A-law. Patter reads every call as mu-law,
    and one read as the other is noise."""
    import audioop  # Patter brings the backport where Python dropped it

    frame = json.loads(raw)
    media = frame.get("media")
    if frame.get("event") != "media" or not media or not media.get("payload"):
        return raw
    pcm = audioop.alaw2lin(base64.b64decode(media["payload"]), 2)
    media["payload"] = base64.b64encode(audioop.lin2ulaw(pcm, 2)).decode()
    return json.dumps(frame)


async def admit_stream(websocket) -> CallAudio | None:
    """Read a media stream up to the frame that names its call, and hand it on
    only if the call is one the carrier vouched for."""
    await websocket.accept()
    frames: list[str] = []
    start: dict = {}
    try:
        async with asyncio.timeout(10):
            while not start and len(frames) < 5:
                raw = await websocket.receive_text()
                frames.append(raw)
                frame = json.loads(raw)
                if frame.get("event") == "start":
                    start = frame.get("start") or {}
    except Exception as exc:  # noqa: BLE001 - whatever it is, it is not a call
        log("a media stream never said which call it carries", error=repr(exc))
        return None
    call_id = str(start.get("call_control_id") or start.get("callSid") or "")
    if ADMITTED.get(call_id) is None:
        log("refusing a media stream for a call the carrier never announced",
            call=repr(call_id[:80]), claims=repr(str(start.get("from", ""))[:40]))
        await websocket.close(code=1008)
        return None
    encoding = str((start.get("media_format") or start.get("mediaFormat") or {}).get("encoding", ""))
    if encoding and encoding not in ("PCMU", "PCMA", "audio/x-mulaw"):
        log("the carrier is streaming a codec this shell cannot read; the caller will not be understood",
            encoding=encoding)
    return CallAudio(websocket, frames, encoding)


def guard_stream(bridge):
    """Wrap Patter's media bridge: admit the call, then give it a voice of its
    own. It is closed as the call ends, so a shared one answers the first call
    after a start and is dead air on every one after."""
    async def guarded(websocket, agent, *args, **kwargs):
        audio = await admit_stream(websocket)
        if audio is None:
            return
        log("the audio of a call is connected")
        agent = dataclasses.replace(agent, tts=build_tts())
        await bridge(audio, agent, *args, **kwargs)
    return guarded


def remember_dialled(adapter) -> None:
    """Admit the calls this shell places, whose id the carrier returns."""
    dial = adapter.initiate_call

    async def initiate_call(self, from_number, to_number, stream_url, *args, **kwargs):
        call_id = await dial(self, from_number, to_number, stream_url, *args, **kwargs)
        ADMITTED.add(str(call_id), "outbound", to_number, stream_url=stream_url)
        return call_id

    adapter.initiate_call = initiate_call


def listen_for_beep(adapter) -> None:
    """Have Telnyx call it a machine once it hears the beep. Patter asks for the
    end of the greeting, which somebody saying "hello?" twice passes for."""
    dial = adapter.initiate_call

    async def initiate_call(self, *args, **kwargs):
        post = self._client.post

        def send(path, *, json, **more):
            if "answering_machine_detection" in json:
                json = {**json, "answering_machine_detection": "detect_beep"}
            return post(path, json=json, **more)

        self._client.post = send
        return await dial(self, *args, **kwargs)

    adapter.initiate_call = initiate_call


def take_over(telephony, name: str, replacement) -> None:
    """Replace one of the names Patter's stream module calls. A release that
    moved it must stop the shell here rather than take calls its own way."""
    if not hasattr(telephony, name):
        die(f"this Patter release has no {telephony.__name__}.{name}; pin the release Factor was built for")
    setattr(telephony, name, replacement)


def by_a_later_clock(verify):
    """Patter's own check of a signature, with its clock put CLOCK_BEHIND_S on.

    It refuses a webhook stamped later than this machine's time as forged, and
    a clock that is a second slow does that to one in twenty genuine ones."""
    later = types.SimpleNamespace(time=lambda: time.time() + CLOCK_BEHIND_S)
    return types.FunctionType(verify.__code__, {**verify.__globals__, "time": later}, verify.__name__,
                              verify.__defaults__, verify.__closure__)


def guard_calls() -> None:
    """Put the checks above, and Factor's own conversation, in Patter's way."""
    name = CARRIER.get("name")
    if name == "telnyx":
        from getpatter import server
        from getpatter.providers.telnyx_adapter import TelnyxAdapter
        from getpatter.telephony import telnyx

        verify = by_a_later_clock(server._validate_telnyx_signature)

        def verified(raw_body, *args, **kwargs) -> bool:
            genuine = verify(raw_body, *args, **kwargs)
            if genuine:
                admit_signed_webhook(raw_body)
            return genuine

        server._validate_telnyx_signature = verified
        telnyx.telnyx_stream_bridge = guard_stream(telnyx.telnyx_stream_bridge)
        take_over(telnyx, "PipelineStreamHandler", converse)
        listen_for_beep(TelnyxAdapter)
        remember_dialled(TelnyxAdapter)
        return

    from getpatter.providers.twilio_adapter import TwilioAdapter
    from getpatter.telephony import twilio

    answer = twilio.twilio_webhook_handler

    # Patter calls this only once Twilio's signature has checked out.
    def answered(call_sid, caller, callee, *args, **kwargs):
        ADMITTED.add(call_sid, "inbound", callee)
        if caller_allowed(caller):
            rehearse(CFG.get("first_message", ""))
        return answer(call_sid, caller, callee, *args, **kwargs)

    twilio.twilio_webhook_handler = answered
    twilio.twilio_stream_bridge = guard_stream(twilio.twilio_stream_bridge)
    take_over(twilio, "PipelineStreamHandler", converse)
    remember_dialled(TwilioAdapter)


def written_out(entries) -> str:
    lines = []
    for entry in entries or []:
        if isinstance(entry, dict):
            role = entry.get("role", "?")
            text = entry.get("text") or entry.get("content") or ""
        else:
            role = getattr(entry, "role", "?")
            text = getattr(entry, "text", "")
        if text:
            lines.append(f"{role}: {text}")
    return "\n".join(lines)


# ----------------------------------------------------------------- call hooks


async def on_call_start(event: dict) -> None:
    call_id = str(event.get("call_id") or "")
    caller = str(event.get("caller") or "")
    admitted = ADMITTED.get(call_id) or {}
    callee = str(event.get("callee") or admitted.get("callee") or "")
    direction = admitted.get("direction", "inbound")

    if direction == "inbound" and not caller_allowed(caller):
        log("rejecting a caller who is not on the allowlist", caller=caller, call=call_id)
        await asyncio.to_thread(carrier_hangup, call_id)
        return

    local_id = CALLS.adopt(call_id, caller, callee, direction)
    await asyncio.to_thread(notify, {
        "event": "call_started",
        "call_id": local_id,
        "session_id": call_id,
        "from": caller,
        "to": callee,
        "direction": direction,
    })

    live = CALLS.get(call_id)
    if live is not None:
        live["timer"] = spawn(enforce_max_duration(call_id))


async def enforce_max_duration(call_id: str) -> None:
    """Hang up a call that has run past its budget. A phone line left open by a
    confused conversation is a bill, so the limit is enforced here rather than
    trusted to the model."""
    try:
        await asyncio.sleep(MAX_CALL_SECONDS)
    except asyncio.CancelledError:
        return
    log("call exceeded max_call_minutes; hanging up", call=call_id, seconds=MAX_CALL_SECONDS)
    await asyncio.to_thread(carrier_hangup, call_id)


async def on_transcript(event: dict) -> None:
    """Keep what was said. Patter's own transcript reaches on_call_end empty."""
    live = CALLS.get(str(event.get("call_id") or ""))
    if live is not None:
        live["said"].append({"role": event.get("role"), "text": event.get("text")})


async def on_call_end(event: dict) -> None:
    call_id = str(event.get("call_id") or "")
    live = CALLS.drop(call_id) or {}
    timer = live.get("timer")
    if timer is not None:
        timer.cancel()

    transcript = written_out(live.get("said"))
    if live.get("machine"):
        status = "voicemail"
    elif not transcript:
        status = "no-answer"
    else:
        status = "completed"

    await asyncio.to_thread(notify, {
        "event": "call_ended",
        "call_id": live.get("local", call_id),
        "session_id": call_id,
        "status": status,
        "transcript": transcript,
    })
    await asyncio.to_thread(keep_detector)


def on_machine_detection(result) -> None:
    """Twilio's verdict on who answered. Only a beep proves a machine: a person
    who says "hello?" and waits is taken for one that has finished its greeting.
    Telnyx's beep arrives as a webhook of its own."""
    if result.raw == "machine_end_beep":
        spawn(leave_message(result.call_id))


async def leave_message(call_id: str) -> None:
    """Leave a message after the beep and hang up. Patter would have the carrier
    read it, and the carrier reads every language in an English voice."""
    live = CALLS.get(call_id)
    if live is None or live["machine"]:
        return
    live["machine"] = True
    log("a machine answered; leaving a message", call=call_id)
    await live["talk"].leave(CFG["voicemail_message"])
    await asyncio.to_thread(carrier_hangup, call_id)


# ---------------------------------------------------------------- control API


class ControlHandler(BaseHTTPRequestHandler):
    """Factor's side door: is the shell alive, and please dial this number."""

    server_version = "FactorVoiceShell/1"
    loop: asyncio.AbstractEventLoop
    phone = None
    agent = None

    def log_message(self, fmt: str, *args: object) -> None:  # quieter than the default
        return

    def _reply(self, status: int, payload: dict) -> None:
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:  # noqa: N802 - http.server's naming
        if self.path.rstrip("/") in ("/health", ""):
            self._reply(200, {"status": "ok", "tier": CFG.get("tier"), "carrier": CARRIER.get("name")})
            return
        self._reply(404, {"error": "not found"})

    def do_POST(self) -> None:  # noqa: N802
        if self.path.rstrip("/") != "/call":
            self._reply(404, {"error": "not found"})
            return
        # Dialling costs money, so it takes the boot secret even on loopback.
        if self.headers.get("Authorization", "") != "Bearer " + BRIDGE_TOKEN:
            self._reply(401, {"error": "unauthorized"})
            return
        length = int(self.headers.get("Content-Length") or 0)
        try:
            payload = json.loads(self.rfile.read(length) or b"{}")
        except ValueError as exc:
            self._reply(400, {"error": f"invalid json: {exc}"})
            return

        to = str(payload.get("to") or "")
        if not callee_allowed(to):
            self._reply(403, {"error": f"{to} is not on the outbound allowlist"})
            return

        local_id = uuid.uuid4().hex
        greeting = str(payload.get("first_message") or "")
        CALLS.expect(local_id, to, greeting)
        future = asyncio.run_coroutine_threadsafe(
            place_call(local_id, to, str(payload.get("goal") or ""), greeting),
            self.loop,
        )
        try:
            future.result(timeout=30)
        except Exception as exc:  # noqa: BLE001 - reported to Factor verbatim
            CALLS.give_up(local_id)
            self._reply(502, {"error": f"the carrier refused the call: {exc}"})
            return
        self._reply(200, {"call_id": local_id})


# Tasks are kept referenced so the event loop cannot garbage-collect a call
# that is still ringing.
BACKGROUND: set[asyncio.Task] = set()


def spawn(coro) -> asyncio.Task:
    task = asyncio.create_task(coro)
    BACKGROUND.add(task)
    task.add_done_callback(BACKGROUND.discard)
    return task


async def place_call(local_id: str, to: str, goal: str, greeting: str) -> None:
    """Start dialling and return.

    phone.call() may return as soon as the carrier accepts the request or stay
    open for the whole conversation, so this waits only long enough to catch an
    outright refusal and then lets it run."""
    rehearse(greeting or CFG.get("first_message", ""))
    task = spawn(build_call(ControlHandler.phone, ControlHandler.agent, to, local_id))
    done, _ = await asyncio.wait({task}, timeout=5)
    if task in done:
        task.result()  # re-raises a carrier refusal to the control API
    spawn(watch_for_answer(local_id, to))
    log("dialling", to=to, call=local_id, goal=goal[:80])


async def build_call(phone, agent, to: str, local_id: str) -> None:
    kwargs = {
        "to": to,
        "agent": agent,
        "machine_detection": bool(CFG.get("machine_detection", True)),
        "ring_timeout": RING_TIMEOUT,
        "on_machine_detection": on_machine_detection,
    }
    try:
        await phone.call(**kwargs)
    except TypeError:
        accepted = set(inspect.signature(phone.call).parameters)
        await phone.call(**{k: v for k, v in kwargs.items() if k in accepted})


async def watch_for_answer(local_id: str, to: str) -> None:
    """Report a call that never connected.

    Patter fires no end event for a call that was never answered, and an agent
    that is never told how its call went is worse than one that cannot call at
    all."""
    await asyncio.sleep(RING_TIMEOUT + 15)
    if CALLS.give_up(local_id) is None:
        return  # it connected; on_call_end owns it now
    log("outbound call was never answered", to=to, call=local_id)
    await asyncio.to_thread(notify, {
        "event": "call_ended",
        "call_id": local_id,
        "status": "no-answer",
        "transcript": "",
    })


def serve_control(loop: asyncio.AbstractEventLoop, phone, agent) -> ThreadingHTTPServer:
    ControlHandler.loop = loop
    ControlHandler.phone = phone
    ControlHandler.agent = agent
    server = ThreadingHTTPServer((CFG.get("control_host", "127.0.0.1"), int(CFG["control_port"])), ControlHandler)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, name="factor-control", daemon=True).start()
    log("control api listening", port=CFG["control_port"])
    return server


# ----------------------------------------------------------------------- main

def build_carrier():
    """The carrier Patter dials through. Factor's config layer refuses anything
    other than these two long before the shell starts."""
    name = CARRIER.get("name")
    if name == "twilio":
        from getpatter import Twilio

        return build(Twilio, account_sid=CARRIER["account_sid"], auth_token=CARRIER["auth_token"])
    if name == "telnyx":
        from getpatter import Telnyx

        return build(Telnyx, api_key=CARRIER["api_key"], connection_id=CARRIER["connection_id"],
                     public_key=telnyx_public_key(CARRIER.get("public_key", "")))
    die(f"carrier {name!r} is not wired in this shell")


def ignore_tunnel_api_host() -> None:
    """Keep Patter from reading a failed tunnel as a working one.

    It takes the first trycloudflare.com address cloudflared prints for the
    tunnel's own, and when the request for a tunnel fails, the address in the
    error is the API's. The carrier would be pointed at that, and every call
    lost, behind a shell that reports itself healthy."""
    from getpatter import tunnel

    tunnel._TUNNEL_URL_RE = re.compile(r"https://((?!api\.)[a-zA-Z0-9-]+\.trycloudflare\.com)")


async def main() -> None:
    from getpatter import Agent, Patter

    check_detector()
    guard_calls()
    carrier = build_carrier()
    quick_tunnel = CFG.get("tunnel") == "quick"
    if quick_tunnel:
        ignore_tunnel_api_host()
    phone = build(
        Patter,
        carrier=carrier,
        phone_number=CARRIER["phone_number"],
        webhook_url="" if quick_tunnel else public_host(CFG.get("webhook_url", "")),
        tunnel=True if quick_tunnel else None,
        persist=False,
    )

    # The conversation is Factor's (converse), so what Patter needs to know of
    # the agent is its voice and its greeting.
    agent = build(
        Agent,
        system_prompt="",
        provider="pipeline",
        tts=build_tts(),
        language=CFG.get("language", "en"),
        first_message=CFG.get("first_message", ""),
        prewarm=False,  # it would warm a voice connection converse never takes
    )

    serve_control(asyncio.get_running_loop(), phone, agent)
    if CARRIER.get("name") == "twilio" and not ANSWER_CALLS:
        leave_twilio_number_alone()
    if CARRIER.get("name") == "telnyx":
        # Started before serve(), which does not return: it waits on the same
        # hostname serve() is about to publish.
        spawn(register_telnyx_webhook(phone))
    log("starting patter", tier=CFG.get("tier"), tunnel=CFG.get("tunnel"), port=CFG.get("webhook_port"))
    await build(
        phone.serve,
        agent=agent,
        port=int(CFG.get("webhook_port") or 8000),
        on_call_start=on_call_start,
        on_call_end=on_call_end,
        on_transcript=on_transcript,
        # The dashboard fails open without a token, and this process holds
        # carrier credentials: it stays off.
        dashboard=False,
        tunnel=quick_tunnel,
    )


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass
