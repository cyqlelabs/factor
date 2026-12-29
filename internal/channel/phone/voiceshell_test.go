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
    stt: object = None
    vad: object = None
    tts: object = None

class Whisper:
    """What the script needs of Patter's adapter: where audio goes, and when."""
    def __init__(self, **kwargs):
        self._buffer, self._pending, self._audio_bytes_sent = bytearray(), set(), 0
        self.sentences, self.closed = [], False
    async def connect(self):
        pass
    async def _transcribe_and_enqueue(self, pcm):
        await asyncio.sleep(0.02 if len(pcm) > 40000 else 0)
        self.sentences.append(bytes(pcm))
    async def close(self):
        assert not self._buffer, "the line's silence was left to be transcribed"
        self.closed = True

class Detector:
    """Silero, scripted: hears speech in any frame that is not silence."""
    def __init__(self):
        self.speaking, self.quiet, self.resets = False, 0, 0
    @classmethod
    def for_phone_call(cls, min_silence_duration):
        made = cls()
        made.pause = min_silence_duration
        return made
    async def process_frame(self, pcm, rate):
        self.quiet = 0 if any(pcm) else self.quiet + len(pcm) / 2 / rate
        if any(pcm) and not self.speaking:
            self.speaking = True
            return types.SimpleNamespace(type="speech_start")
        if self.speaking and self.quiet >= self.pause:
            self.speaking = False
            return types.SimpleNamespace(type="speech_end")
    def reset(self):
        self.speaking, self.resets = False, self.resets + 1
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
mod.build_tts, mod.build_ears = object, lambda: {"stt": object()}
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

// Patter closes the speech providers as a call ends. Shared ones made every
// call after the first one silent.
func TestScriptGivesEachCallItsOwnSpeechProviders(t *testing.T) {
	runShellTest(t, `
used = []
async def bridge(websocket, agent, **kwargs):
    used.append((agent.stt, agent.vad, agent.tts))
mod.build_tts, mod.build_ears = object, lambda: {"stt": object(), "vad": object()}
shared = Agent(stt=object(), vad=object(), tts=object())
for call in ("one", "two"):
    mod.ADMITTED.add(call, "inbound")
    asyncio.run(mod.guard_stream(bridge)(websocket=stream(call), agent=shared))
for what, *each in zip(("transcriber", "detector", "voice"), *used, (shared.stt, shared.vad, shared.tts)):
    assert len({id(x) for x in each}) == 3, f"a {what} was reused"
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
mod.ALLOW_FROM = ["+15550001111"]
mod.CALLS.expect("local-1", "+15550001111")

class Adapter:
    async def initiate_call(self, from_number, to_number, stream_url, **kwargs):
        return "carrier-1"
mod.remember_dialled(Adapter)

async def scenario():
    call = await Adapter().initiate_call("+15550002222", "+15550001111", "wss://x", ring_timeout=25)
    await mod.on_call_start({"call_id": call, "caller": "+15550002222", "callee": "", "direction": "inbound"})
    await mod.on_transcript({"call_id": call, "role": "user", "text": "hello", "history": []})
    await mod.on_transcript({"call_id": "someone-else", "role": "user", "text": "lost"})
    await mod.on_call_end({"call_id": call, "transcript": []})

    await mod.on_call_start({"call_id": "stranger", "caller": "+15559998888", "callee": "+15550002222"})
asyncio.run(scenario())

started, ended = told
assert (started["direction"], started["call_id"], started["to"]) == ("outbound", "local-1", "+15550001111"), started
assert (ended["status"], ended["transcript"]) == ("completed", "user: hello"), ended
assert hung_up == ["stranger"], hung_up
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
telnyx = module("getpatter.telephony.telnyx", telnyx_stream_bridge=bridge)
twilio = module("getpatter.telephony.twilio", twilio_stream_bridge=bridge,
                twilio_webhook_handler=lambda sid, caller, callee, host: "<Response/>")

mod.guard_calls()
body = lambda call: json.dumps({"data": {"payload": {"call_control_id": call, "direction": "incoming"}}}).encode()
assert server._validate_telnyx_signature(body("signed"), "good") is True
assert server._validate_telnyx_signature(body("unsigned"), "bad") is False
assert mod.ADMITTED.get("signed") and mod.ADMITTED.get("unsigned") is None
asyncio.run(telnyx.telnyx_stream_bridge(websocket=stream("unsigned"), agent=Agent()))

mod.CARRIER = {"name": "twilio"}
mod.guard_calls()
assert twilio.twilio_webhook_handler("CA1", "+15550001111", "+15550002222", "host") == "<Response/>"
assert mod.ADMITTED.get("CA1") == {"direction": "inbound", "callee": "+15550002222"}
asyncio.run(twilio.twilio_stream_bridge(websocket=stream("CA2"), agent=Agent()))
`)
}

// Patter's Whisper adapter uploads a blind second at a time: "¿qué hora es?"
// reached the agent as "¿qué hora?", and a long sentence as several turns.
func TestScriptSendsASentenceWhole(t *testing.T) {
	runShellTest(t, `
module("getpatter"); module("getpatter.providers")
module("getpatter.providers.silero_vad", SileroVAD=Detector)
FRAME = 640
quiet, voice = bytes(FRAME), lambda n: bytes([n]) * FRAME

async def caller(stt, vad, *spans):
    # As Patter does it: the detector first, then the transcriber.
    for frame, seconds in spans:
        for _ in range(int(seconds * 50)):
            event = await vad.process_frame(frame, 16000)
            if event is not None and event.type == "speech_end":
                stt.finalize()
            await stt.send_audio(frame)

async def scenario():
    stt = mod.whole_sentences(Whisper)()
    vad = mod.build_vad(stt)
    await stt.connect()
    await caller(stt, vad, (quiet, 5), (voice(1), 1.5), (quiet, 0.3), (voice(1), 1.5), (quiet, 1), (voice(2), 0.5), (quiet, 1))
    await asyncio.gather(*stt._pending)
    first, second = stt.sentences
    assert first.count(1) == 3 * 32000, "the sentence was cut"
    assert len(first) < 4.7 * 32000, f"{len(first) / 32000} s sent for a 3.3 s sentence"
    assert first.startswith(bytes(16000)), "nothing was kept from before the detector was sure"
    assert second.count(2) == 0.5 * 32000 and not second.count(1), "sentences ran together"

    # Someone who never pauses is still heard, with nothing lost at the seam.
    stt.sentences.clear()
    await caller(stt, vad, (voice(3), 40), (quiet, 1))
    await asyncio.gather(*stt._pending)
    assert len(stt.sentences) == 2 and sum(x.count(3) for x in stt.sentences) == 40 * 32000

    # A turn starting resets the detector, which then never says "stopped".
    stt.sentences.clear()
    await caller(stt, vad, (voice(4), 1))
    vad.reset()
    await asyncio.gather(*stt._pending)
    assert [x.count(4) for x in stt.sentences] == [32000], "words were lost to a reset"

    # A click is not worth a transcription, and neither is the line's silence.
    stt.sentences.clear()
    await caller(stt, vad, (voice(5), 0.02))
    vad.reset()
    await caller(stt, vad, (quiet, 1))
    await stt.close()
    assert stt.sentences == [] and stt.closed
asyncio.run(scenario())
`)
}

// A transcriber that streams finds the sentences itself and is driven by nobody.
func TestScriptLeavesAStreamingTranscriberAlone(t *testing.T) {
	runShellTest(t, `
module("getpatter"); module("getpatter.providers")
module("getpatter.providers.silero_vad", SileroVAD=Detector)
vad = mod.build_vad(object())
vad.reset()
assert vad.resets == 1
assert asyncio.run(vad.process_frame(b"\x01" * 640, 16000)).type == "speech_start"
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
    mod.build_vad(object())
except SystemExit:
    pass
assert "getpatter[silero]" in said[0], said
`)
}
