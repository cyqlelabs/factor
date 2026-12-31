package phone

import "testing"

// shellFixtures stands in for the parts of Patter the script touches, so these
// tests run where Patter was never installed.
const shellFixtures = `
import asyncio, base64, dataclasses, json, types

class Socket:
    """A carrier's media stream: what it will send, and how it was closed."""
    def __init__(self, *frames):
        self.frames, self.closed, self.accepts = [json.dumps(f) for f in frames], None, 0
    async def accept(self):
        self.accepts += 1
    async def receive_text(self):
        return self.frames.pop(0)
    async def close(self, code=1000):
        self.closed = code

def stream(call_id, encoding="PCMU", audio=b""):
    return Socket({"event": "connected"},
                  {"event": "start", "start": {"call_control_id": call_id, "from": "+15550001111",
                                               "media_format": {"encoding": encoding}}},
                  {"event": "media", "media": {"payload": base64.b64encode(audio).decode()}})

def module(name, **members):
    sys.modules[name] = made = types.ModuleType(name)
    for key, value in members.items():
        setattr(made, key, value)
    parent, _, child = name.rpartition(".")
    if parent:
        setattr(sys.modules[parent], child, made)
    return made

@dataclasses.dataclass(frozen=True)
class Agent:
    tts: object = None
    first_message: str = ""
`

func runShellTest(t *testing.T, snippet string) {
	t.Helper()
	runShellFunc(t, "http://127.0.0.1:1", shellFixtures+snippet)
}

// Telnyx's portal and API give the bare key and Patter loads only the DER form,
// reporting the other as a bad signature: every genuine call was refused.
func TestScriptGivesPatterTheTelnyxKeyItCanLoad(t *testing.T) {
	runShellTest(t, `
bare = base64.b64encode(bytes(range(32))).decode()
wrapped = mod.telnyx_public_key(bare)
raw = base64.b64decode(wrapped)
assert raw.hex() == "302a300506032b6570032100" + bytes(range(32)).hex(), raw.hex()
assert mod.telnyx_public_key(wrapped) == wrapped, "a key already in DER form was changed"

refused = []
mod.die = lambda message: refused.append(message) or sys.exit(1)
try:
    mod.telnyx_public_key("KEY_not-the-public-one")
except SystemExit:
    pass
assert "telnyx_public_key" in refused[0], refused
`)
}

// Patter puts wss:// and https:// in front of the address itself.
func TestScriptHandsPatterABareHostname(t *testing.T) {
	runShellTest(t, `
for given in ("https://phone.example.com", "https://phone.example.com/", "phone.example.com"):
    assert mod.public_host(given) == "phone.example.com", given
assert mod.public_host("") == ""
`)
}

// The audio socket is public and Patter believes the caller number in its first
// frame, so a stream nobody vouched for must never reach the agent.
func TestScriptRefusesAStreamTheCarrierNeverAnnounced(t *testing.T) {
	runShellTest(t, `
reached = []
async def bridge(websocket, agent, **kwargs):
    reached.append(websocket)
mod.build_tts = object
guarded = mod.guard_stream(bridge)

for forged in (stream("never-announced"), Socket({"event": "media"}), Socket({"event": "start", "start": {}})):
    asyncio.run(guarded(websocket=forged, agent=Agent()))
assert reached == [], "a forged stream reached the agent"

forged = stream("never-announced")
asyncio.run(guarded(websocket=forged, agent=Agent()))
assert forged.closed == 1008, forged.closed

mod.admit_signed_webhook(b'{"data":{"payload":{"call_control_id":"real","direction":"incoming","to":"+15550002222"}}}')
for junk in (b"not json", b"[]", b'{"data":{"payload":null}}', b'{"data":{"payload":{}}}'):
    mod.admit_signed_webhook(junk)
real = stream("real")
asyncio.run(guarded(websocket=real, agent=Agent()))
assert len(reached) == 1 and real.closed is None

async def replay(ws):
    await ws.accept()
    return [json.loads(await ws.receive_text())["event"] for _ in range(3)]
assert asyncio.run(replay(reached[0])) == ["connected", "start", "media"], "the frames read to admit the call were lost"
assert real.accepts == 1, "the socket was accepted twice"
`)
}

func TestScriptForgetsTheOldestAdmittedCalls(t *testing.T) {
	runShellTest(t, `
for i in range(mod.ADMITTED.KEPT + 5):
    mod.ADMITTED.add(f"call-{i}", "inbound")
assert mod.ADMITTED.get("call-4") is None and mod.ADMITTED.get("call-5") is not None
`)
}

// Patter closes the voice as a call ends. A shared one made every call after the
// first one silent.
func TestScriptGivesEachCallItsOwnVoice(t *testing.T) {
	runShellTest(t, `
used = []
async def bridge(websocket, agent, **kwargs):
    used.append(agent.tts)
mod.build_tts = object
shared = Agent(tts=object())
for call in ("one", "two"):
    mod.ADMITTED.add(call, "inbound")
    asyncio.run(mod.guard_stream(bridge)(websocket=stream(call), agent=shared))
assert len({id(x) for x in (*used, shared.tts)}) == 3, "a voice was reused"
`)
}

// Telnyx streams the phone network's own codec; Patter reads all of it as
// mu-law.
func TestScriptTurnsALawIntoTheCodecPatterReads(t *testing.T) {
	runShellTest(t, `
try:
    import audioop
except ImportError:
    raise SystemExit(0)  # Patter installs the backport beside itself
pcm = b"".join(int(8000 * ((i % 40) / 20 - 1)).to_bytes(2, "little", signed=True) for i in range(160))

async def heard(encoding, law):
    mod.ADMITTED.add("c", "inbound")
    ws = await mod.admit_stream(stream("c", encoding, law))
    frames = [json.loads(await ws.receive_text()) for _ in range(3)]
    return audioop.ulaw2lin(base64.b64decode(frames[2]["media"]["payload"]), 2)

for encoding, law in (("PCMA", audioop.lin2alaw(pcm, 2)), ("PCMU", audioop.lin2ulaw(pcm, 2))):
    got = asyncio.run(heard(encoding, law))
    error = audioop.rms(audioop.add(got, audioop.mul(pcm, 2, -1), 2), 2)
    assert error < audioop.rms(pcm, 2) / 20, f"{encoding} arrived as noise: {error}"
`)
}

// Patter calls every call inbound and hands over an empty transcript, so a call
// Factor placed was hung up as a stranger's and reported as never answered.
func TestScriptReportsACallItPlaced(t *testing.T) {
	runShellTest(t, `
told, hung_up = [], []
mod.notify, mod.carrier_hangup = told.append, hung_up.append
mod.phonecall.detector = object
mod.ALLOW_FROM = ["+15550001111"]
mod.CALLS.expect("local-1", "+15550001111", "Hola, te llamo yo.")

class Adapter:
    async def initiate_call(self, from_number, to_number, stream_url, **kwargs):
        return "carrier-1"
mod.remember_dialled(Adapter)

async def scenario():
    call = await Adapter().initiate_call("+15550002222", "+15550001111", "wss://x", ring_timeout=25)
    await mod.on_call_start({"call_id": call, "caller": "+15550002222", "callee": "", "direction": "inbound"})
    await mod.on_transcript({"call_id": call, "role": "user", "text": "hello", "history": []})
    await mod.on_transcript({"call_id": "someone-else", "role": "user", "text": "lost"})
    for _ in range(40):
        await mod.on_transcript({"call_id": call, "role": "user", "text": "mhm"})
    await mod.on_call_end({"call_id": call, "transcript": []})

    await mod.on_call_start({"call_id": "stranger", "caller": "+15559998888", "callee": "+15550002222"})
asyncio.run(scenario())

started, ended = told
assert (started["direction"], started["call_id"], started["to"]) == ("outbound", "local-1", "+15550001111"), started
assert (ended["status"], ended["transcript"]) == ("completed", "user: hello" + "\nuser: mhm" * 40), ended
assert hung_up == ["stranger"], hung_up
`)
}

// Patter asks Telnyx for the audio as it answers a call, and a call Factor
// placed is not its to answer: whoever picked up heard nothing.
func TestScriptConnectsTheAudioOfACallItPlaced(t *testing.T) {
	runShellTest(t, `
import contextlib, io, time, urllib.error
asked, hung_up = [], []
refuse = False
def urlopen(request, timeout=0):
    asked.append((request.full_url, json.loads(request.data)))
    if refuse:
        raise urllib.error.URLError("refused")
    return contextlib.closing(io.BytesIO(b"{}"))
mod.urllib.request.urlopen = urlopen
mod.carrier_hangup = hung_up.append

class Adapter:
    async def initiate_call(self, from_number, to_number, stream_url, **kwargs):
        return "v3:out/1"
mod.remember_dialled(Adapter)

# Telnyx names the direction as a call begins and never again.
def webhook(event, call="v3:out/1", **more):
    mod.admit_signed_webhook(json.dumps({"data": {"event_type": event, "payload": {
        "call_control_id": call, "from": "+15550002222", "to": "+15550001111", **more}}}).encode())

async def settle():
    while mod.BACKGROUND:
        await asyncio.gather(*mod.BACKGROUND)

async def scenario():
    global refuse
    await Adapter().initiate_call("+15550002222", "+15550001111", "wss://phone.example/ws/telnyx/stream/outbound")
    webhook("call.initiated", direction="outgoing")
    webhook("call.hangup")
    webhook("call.initiated", direction="incoming", call="theirs")
    webhook("call.answered", call="theirs")
    webhook("call.answered", call="never-announced")
    await settle()
    assert asked == [], f"asked for audio nobody was there to hear: {asked}"

    webhook("call.answered")
    await settle()
    call = mod.ADMITTED.get("v3:out/1")
    assert call["direction"] == "outbound", "a placed call turned into a stranger's"
    assert call["callee"] == "+15550001111" and call["picked_up"] <= time.monotonic(), call
    (url, body), = asked
    assert url == mod.TELNYX_API + "/v2/calls/v3%3Aout%2F1/actions/streaming_start", url
    assert body["stream_url"] == ("wss://phone.example/ws/telnyx/stream/v3%3Aout%2F1"
                                  "?caller=%2B15550002222&callee=%2B15550001111"), body
    assert (body["stream_bidirectional_mode"], body["stream_bidirectional_codec"]) == ("rtp", "PCMU"), body
    assert hung_up == [], hung_up

    refuse = True
    webhook("call.answered")
    await settle()
    assert mod.ADMITTED.get("v3:out/1")["picked_up"] == call["picked_up"], "a webhook sent twice moved the pick-up"
    assert hung_up == ["v3:out/1"], "a call nobody can hear was left open"
asyncio.run(scenario())
`)
}

// Telnyx took a person who said "hello?" for a machine that had finished its
// greeting, and talked over them.
func TestScriptLeavesAMessageOnlyAfterABeep(t *testing.T) {
	runShellTest(t, `
sent, left, hung_up = [], [], []
class Client:
    async def post(self, path, *, json):
        sent.append(json)
class Adapter:
    def __init__(self):
        self._client = Client()
    async def initiate_call(self, from_number, to_number, stream_url, machine_detection):
        await self._client.post("/calls", json={"to": to_number, **(
            {"answering_machine_detection": "greeting_end"} if machine_detection else {})})
mod.listen_for_beep(Adapter)
for detecting in (True, False):
    asyncio.run(Adapter().initiate_call("+15550002222", "+15550001111", "wss://x", machine_detection=detecting))
assert sent == [{"to": "+15550001111", "answering_machine_detection": "detect_beep"}, {"to": "+15550001111"}], sent

class Talk:
    async def leave(self, message):
        left.append(message)
mod.carrier_hangup = hung_up.append
mod.CFG["voicemail_message"] = "Te llamo más tarde."

def webhook(event, **more):
    mod.admit_signed_webhook(json.dumps({"data": {"event_type": event, "payload": {"call_control_id": "out", **more}}}).encode())
def twilio(raw):
    mod.on_machine_detection(types.SimpleNamespace(call_id="out", raw=raw))

async def scenario(*verdicts):
    left.clear(); hung_up.clear()
    mod.CALLS.adopt("out", "+15550002222", "+15550001111", "outbound")
    mod.CALLS.get("out")["talk"] = Talk()
    for verdict in verdicts:
        verdict()
    while mod.BACKGROUND:
        await asyncio.gather(*mod.BACKGROUND)
    return mod.CALLS.drop("out")["machine"]

mod.ADMITTED.add("out", "outbound")
beep = lambda: webhook("call.machine.greeting.ended", result="beep_detected")
for person in (lambda: webhook("call.machine.detection.ended", result="machine"),
               lambda: webhook("call.machine.greeting.ended", result="ended"),
               lambda: webhook("call.machine.greeting.ended", result="not_sure"),
               lambda: twilio("machine_end_silence"), lambda: twilio("human")):
    assert asyncio.run(scenario(person)) is False and left == [] and hung_up == [], (left, hung_up)
for machine in (beep, lambda: twilio("machine_end_beep")):
    assert asyncio.run(scenario(machine, machine)) is True
    assert (left, hung_up) == (["Te llamo más tarde."], ["out"]), (left, hung_up)
`)
}

// Patter takes a webhook from the future for a forged one, and a clock a second
// behind Telnyx's turned away one in twenty: a call was answered late, or not
// until Telnyx sent the news of it again.
func TestScriptForgivesAClockThatIsBehind(t *testing.T) {
	runShellTest(t, `
import time
def validate(raw_body, signature, timestamp, public_key, tolerance_sec=300):
    age = time.time() - int(timestamp)
    return signature == "good" and 0 <= age <= tolerance_sec
validate.__globals__["time"] = time
module("getpatter"); module("getpatter.providers"); module("getpatter.telephony")
server = module("getpatter.server", _validate_telnyx_signature=validate)
module("getpatter.providers.telnyx_adapter", TelnyxAdapter=type("T", (), {"initiate_call": None}))
module("getpatter.telephony.telnyx", telnyx_stream_bridge=None, PipelineStreamHandler=object)
mod.guard_calls()
def taken(ahead, signature="good"):
    return server._validate_telnyx_signature(b"{}", signature, str(int(time.time() + ahead)), "key")
assert taken(0) and taken(3) and taken(-200), "a genuine webhook was refused"
assert not taken(3, "bad"), "a forged one was let in"
assert not taken(600) and not taken(-600), "one from another time was let in"
`)
}

// The checks only count if Patter runs into them, and its own names are how
// they are put in its way.
func TestScriptGuardsBothCarriers(t *testing.T) {
	runShellTest(t, `
class Adapter:
    async def initiate_call(self, *args, **kwargs):
        return "dialled"
async def bridge(websocket, agent, **kwargs):
    raise AssertionError("an unannounced stream got through")

module("getpatter"); module("getpatter.providers"); module("getpatter.telephony")
server = module("getpatter.server", _validate_telnyx_signature=lambda body, signature: signature == "good")
module("getpatter.providers.telnyx_adapter", TelnyxAdapter=type("T", (Adapter,), {}))
module("getpatter.providers.twilio_adapter", TwilioAdapter=type("W", (Adapter,), {}))
telnyx = module("getpatter.telephony.telnyx", telnyx_stream_bridge=bridge, PipelineStreamHandler=object)
twilio = module("getpatter.telephony.twilio", twilio_stream_bridge=bridge, PipelineStreamHandler=object,
                twilio_webhook_handler=lambda sid, caller, callee, host: "<Response/>")

mod.guard_calls()
body = lambda call: json.dumps({"data": {"payload": {"call_control_id": call, "direction": "incoming"}}}).encode()
assert server._validate_telnyx_signature(body("signed"), "good") is True
assert server._validate_telnyx_signature(body("unsigned"), "bad") is False
assert mod.ADMITTED.get("signed") and mod.ADMITTED.get("unsigned") is None
asyncio.run(telnyx.telnyx_stream_bridge(websocket=stream("unsigned"), agent=Agent()))
assert telnyx.PipelineStreamHandler is mod.converse, "Patter still runs the conversation"

mod.CARRIER = {"name": "twilio"}
mod.guard_calls()
async def rings():
    return twilio.twilio_webhook_handler("CA1", "+15550001111", "+15550002222", "host")
assert asyncio.run(rings()) == "<Response/>"
assert mod.ADMITTED.get("CA1") == {"direction": "inbound", "callee": "+15550002222"}
asyncio.run(twilio.twilio_stream_bridge(websocket=stream("CA2"), agent=Agent()))
assert twilio.PipelineStreamHandler is mod.converse, "Patter still runs the conversation"

# A release that renamed what is replaced stops the shell.
del twilio.PipelineStreamHandler
said = []
mod.die = lambda message: said.append(message) or sys.exit(1)
try:
    mod.guard_calls()
except SystemExit:
    pass
assert "PipelineStreamHandler" in said[0], said
`)
}

// A voice that speaks the carrier's codec must not be encoded a second time.
func TestScriptHandsACallToItsOwnConversation(t *testing.T) {
	runShellTest(t, `
import phonecall
phonecall.detector = object
mod.CFG["apology"] = "Perdón."
mod.CALLS.adopt("c", "+15550001111", "+15550002222", "inbound")
for format, native in (("ulaw_8000", True), ("pcm", False)):
    mod.CFG["tts"] = {"format": format}
    sender = types.SimpleNamespace(_input_is_mulaw_8k=False)
    made = mod.converse(agent=Agent(tts="voice", first_message="Hola."), audio_sender=sender, call_id="c",
                        caller="+15550001111", on_metrics=None)
    assert made.audio_sender is sender and sender._input_is_mulaw_8k is native
    assert made._voice._rate == (8000 if native else 32000)
    assert made._greeting == "Hola."
hung_up = []
mod.carrier_hangup = hung_up.append
asyncio.run(made._hang_up())
assert hung_up == ["c"], hung_up

# A call Factor places opens with the words it was given.
mod.CALLS.expect("local-1", "+15550001111", "Te llamo por la reunión.")
mod.CALLS.adopt("c", "+15550002222", "+15550001111", "outbound")
made = mod.converse(agent=Agent(first_message="Hola."), audio_sender=sender, call_id="c")
assert made._greeting == "Te llamo por la reunión.", made._greeting
assert mod.CALLS.get("c")["peer"] == "+15550001111", "a question would be asked as Factor's own number"

# A caller on_call_start turned away gets no conversation, hung up or not.
try:
    mod.converse(agent=Agent(), audio_sender=sender, call_id="stranger")
except PermissionError:
    pass
else:
    raise AssertionError("a caller who was turned away was given a conversation")
`)
}

// What a call opens with is rendered while the phone rings, and what is slow to
// load was loaded for the call before.
func TestScriptHasACallsOpeningReady(t *testing.T) {
	runShellTest(t, `
rendered, broken = [], False
class Voice:
    async def synthesize(self, text):
        if broken:
            raise RuntimeError("no voice")
        rendered.append(text)
        yield b"a"
        yield b"b"
    async def close(self):
        rendered.append("closed")
mod.build_tts = Voice
mod.CFG["first_message"], mod.CFG["apology"], mod.CFG["tts"] = "Hola, soy tu asistente.", "Perdón.", {"format": "pcm"}
dialled = []
async def build_call(phone, agent, to, local_id):
    dialled.append(to)
mod.build_call = build_call
mod.ControlHandler.phone = mod.ControlHandler.agent = None
watched = []
async def watch(local_id, to):
    watched.append(local_id)
mod.watch_for_answer = watch
loaded = []
phonecall = sys.modules["phonecall"]
phonecall.detector = lambda: loaded.append(1) or len(loaded)
mod.notify = lambda payload: None

def webhook(event, call, **more):
    mod.admit_signed_webhook(json.dumps({"data": {"event_type": event, "payload": {"call_control_id": call, **more}}}).encode())

async def scenario():
    global broken
    mod.check_detector()
    mod.CALLS.expect("l", "+15550001111", "Te llamo por la cena.")
    await mod.place_call("l", "+15550001111", "la cena", "Te llamo por la cena.")
    assert await mod.REHEARSED["Te llamo por la cena."] == b"ab" and dialled == ["+15550001111"]
    assert rendered == ["Te llamo por la cena.", "closed"], rendered

    mod.CALLS.adopt("c", "+15550002222", "+15550001111", "outbound")
    mod.ADMITTED.add("c", "outbound", picked_up=12.5)
    made = mod.converse(agent=Agent(tts=Voice()), audio_sender=types.SimpleNamespace(), call_id="c")
    assert [a async for a in made._tts.synthesize("Te llamo por la cena.")] == [b"ab"]
    assert made._says_why and made._picked_up == 12.5 and made._listener._vad == 1
    await mod.on_call_end({"call_id": "c"})
    assert loaded == [1, 1] and mod.SPARE_DETECTOR == [2], "the next call loads its own"

    # Somebody calling in hears a line of its own, rendered as it rings and once.
    rendered.clear()
    mod.ALLOW_FROM = ["+15550001111"]
    webhook("call.initiated", "in", **{"direction": "incoming", "from": "+15550001111"})
    assert await mod.REHEARSED["Hola, soy tu asistente."] == b"ab"
    webhook("call.initiated", "in-2", **{"direction": "incoming", "from": "+15550001111"})
    webhook("call.initiated", "out", direction="outgoing")
    await asyncio.sleep(0.01)
    assert rendered == ["Hola, soy tu asistente.", "closed"], rendered
    mod.REHEARSED.clear()
    webhook("call.initiated", "stranger", **{"direction": "incoming", "from": "+15559998888"})
    assert mod.REHEARSED == {}, "a line was rendered for a caller who will be turned away"

    # One that failed is tried again for the next call, and few are kept.
    broken = True
    mod.rehearse("Hola, soy yo.")
    assert await mod.REHEARSED["Hola, soy yo."] == b""
    broken = False
    mod.rehearse("Hola, soy yo.")
    assert await mod.REHEARSED["Hola, soy yo."] == b"ab"
    for n in range(9):
        mod.rehearse(f"línea {n}")
    assert list(mod.REHEARSED) == ["línea 5", "línea 6", "línea 7", "línea 8"], list(mod.REHEARSED)
asyncio.run(scenario())
`)
}

// channels.phone.command names an interpreter Factor did not set up, so what it
// lacks has to be said in words the status line can show.
func TestScriptNamesAMissingVoiceDetector(t *testing.T) {
	runShellTest(t, `
module("getpatter"); module("getpatter.providers")
sys.modules["getpatter.providers.silero_vad"] = None
said = []
mod.die = lambda message: said.append(message) or sys.exit(1)
try:
    mod.check_detector()
except SystemExit:
    pass
assert "getpatter[silero]" in said[0], said
`)
}
