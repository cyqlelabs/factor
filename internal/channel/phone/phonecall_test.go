package phone

import "testing"

// callFixtures is a phone line, a voice and an agent for the conversation to
// run between. Speech is a frame of one repeated byte, silence a frame of the
// codec's own.
const callFixtures = shellFixtures + `
import phonecall, time

FRAME_S, QUIET, SPEECH, ROOM = 0.02, b"\xff" * 160, b"\x10" * 160, b"\x60" * 160

class Detector:
    """Silero, scripted: hears speech in any frame that is not silence, once
    there has been enough of it to be sure."""
    sure = 0
    def __init__(self):
        self.speaking, self.quiet, self.loud = False, 0, 0
    async def process_frame(self, pcm, rate):
        self.quiet = 0 if any(pcm) else self.quiet + len(pcm) / 2 / rate
        self.loud = self.loud + len(pcm) / 2 / rate if any(pcm) else 0
        if any(pcm) and not self.speaking and self.loud > self.sure:
            self.speaking = True
            return types.SimpleNamespace(type="speech_start")
        if self.speaking and self.quiet >= phonecall.READ_AFTER_S:
            self.speaking = False
            return types.SimpleNamespace(type="speech_end")
    def reset(self):
        self.speaking, self.loud = False, 0

class Line:
    """The carrier: what the caller was sent, and when it was told to stop."""
    def __init__(self):
        self.sent, self.clears = [], 0
    async def send_audio(self, audio):
        self.sent.append(audio)
    async def send_clear(self):
        self.clears += 1
    def seconds(self):
        return sum(map(len, self.sent)) / 32000

class Tts:
    """Speaks each piece as audio numbered for it, a second long unless told."""
    broken, seconds = (), 1
    def __init__(self):
        self.pieces, self.closed = [], False
    async def synthesize(self, text):
        self.pieces.append(text)
        if text in self.broken:
            raise RuntimeError("no voice")
        yield bytes([len(self.pieces)]) * int(32000 * self.seconds)
    async def close(self):
        self.closed = True

class Call:
    def __init__(self, greeting="", texts=(), answers=(), think=0.0, early=True, read_s=0.0, says_why=False):
        self.hung_up = 0
        self.line, self.tts, self.log, self.said = Line(), Tts(), [], []
        self.texts, self.answers, self.asked, self.voices, self.heard, self.ended = list(texts), list(answers), [], [], [], 0
        self.think, self.read_s = think, read_s
        self.talk = phonecall.Conversation(
            sender=self.line, voice=self.tts, bytes_per_s=32000, greeting=greeting, says_why=says_why,
            picked_up=time.monotonic(),
            apology="Perdón, ¿me lo repetís?", vad=Detector(),
            transcribe=self.transcribe, read_early=early, ask=self.ask, hang_up=self.hang_up, said=self.saw, log=lambda message, **kw: self.log.append((message, kw)))
    async def transcribe(self, pcm):
        self.heard.append(pcm)
        text = self.texts.pop(0) if self.texts else ""
        await asyncio.sleep(self.read_s)
        if isinstance(text, Exception):
            raise text
        return phonecall.Heard(text, str(len(self.heard)))
    async def ask(self, question, voices):
        self.asked.append(question)
        self.voices.append(voices)
        try:
            await asyncio.sleep(self.think)
            answer = self.answers.pop(0) if self.answers else "Listo."
            for word in answer.strip("✂☎").split(" "):
                yield word + " "
            if answer.endswith("☎"):
                yield phonecall.HANG_UP
            if answer.endswith("✂"):
                raise RuntimeError("the line to the agent broke")
            yield None
        finally:
            self.ended += 1
    async def hang_up(self):
        self.hung_up += 1
    async def saw(self, role, text):
        self.said.append((role, text))
    async def hears(self, *spans, live=False):
        """Put audio on the line: at the speed of speech, or as fast as it goes."""
        for frame, seconds in spans:
            for _ in range(round(seconds / FRAME_S)):
                await self.talk.on_audio_received(frame)
                await asyncio.sleep(FRAME_S if live else 0)

async def until(what, seconds=8):
    limit = time.monotonic() + seconds
    while not what():
        assert time.monotonic() < limit, "it never happened"
        await asyncio.sleep(0.01)

def run(scenario):
    asyncio.run(asyncio.wait_for(scenario, 30))
`

func runCallTest(t *testing.T, snippet string) {
	t.Helper()
	t.Parallel()
	runShellFunc(t, "http://127.0.0.1:1", callFixtures+snippet)
}

func TestCallLeavesAMessageOverWhateverItWasSaying(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(greeting="Hola, soy Factor.", texts=["Deje su mensaje"], think=5)
    await call.talk.start()
    await until(lambda: call.line.sent)
    await call.hears((QUIET, 5), (SPEECH, 1), (QUIET, 0.7), (SPEECH, 1))
    leaving = asyncio.create_task(call.talk.leave("Te llamo más tarde."))
    await asyncio.sleep(0)
    await call.hears((SPEECH, 2), (QUIET, 1))
    await leaving
    assert call.said[-1] == ("assistant", "Te llamo más tarde."), call.said
    assert call.tts.pieces[-1] == "Te llamo más tarde." and call.line.sent[-1][:1] == bytes([len(call.tts.pieces)])
    asked = list(call.asked)
    await asyncio.sleep(0.2)
    assert call.asked == asked, "it went on talking to the machine"
    await call.talk.cleanup()
run(scenario())
`)
}

func TestCallHearsASentenceWholeAndReadsItInThePause(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["thrown away", "¿Qué hora es?"], answers=["Son las seis de la tarde en casa."])
    await call.talk.start()
    # A breath in the middle is not the end, though it is read as if it were.
    await call.hears((QUIET, 5), (SPEECH, 1), (QUIET, 0.4), (SPEECH, 1), (QUIET, 0.4))
    assert call.asked == [] and len(call.heard) == 2, (call.asked, len(call.heard))
    await call.hears((QUIET, 0.3))
    await until(lambda: call.line.sent)
    assert call.asked == ["¿Qué hora es?"], call.asked
    seconds = len(call.heard[1]) / 32000
    assert 3.2 < seconds < 3.4, f"{seconds} s read of a 2.4 s sentence with its lead-in and its pause"
    assert call.heard[1].startswith(bytes(3200)), "nothing was kept from before the detector was sure"
    await call.talk.cleanup()
    assert call.tts.closed
    assert call.said == [("user", "¿Qué hora es?"), ("assistant", "Son las seis de la tarde en casa.")], call.said

    # One that bills by the request is asked once, when the sentence is over.
    call = Call(texts=["¿Qué hora es?"], early=False)
    await call.talk.start()
    await call.hears((QUIET, 5), (SPEECH, 1), (QUIET, 0.4), (SPEECH, 1), (QUIET, 0.7))
    await until(lambda: call.asked)
    assert len(call.heard) == 1 and call.asked == ["¿Qué hora es?"], (len(call.heard), call.asked)
    await call.talk.cleanup()
run(scenario())
`)
}

func TestCallClosesASentenceTheNetworkWentQuietOn(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["Hola."])
    await call.talk.start()
    await call.hears((SPEECH, 1))
    await until(lambda: call.asked, 3)
    assert call.log[0][1]["unsent"] > 0.3, call.log
    # The silence nobody sent is still a quiet room, where a soft word counts.
    await asyncio.sleep(2.5)
    call.texts = ["Sí."]
    await call.hears((ROOM, 0.2))
    await until(lambda: len(call.asked) == 2, 3)
    # And one who never stops is still answered.
    call.texts = ["una historia larga"]
    await call.hears((SPEECH, 26))
    await until(lambda: len(call.asked) == 3)
    assert call.log[-1][1].get("ended", "limit") == "limit", call.log
    await call.talk.cleanup()
run(scenario())
`)
}

// A sleep on Windows runs a tenth over, and a caller's pause was counted as if
// it had not.
func TestCallCountsSilenceByTheClock(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call, now, tick, real = Call(), 0.0, phonecall.TICK_S * 1.1, asyncio.sleep
    async def late(seconds):
        nonlocal now
        now += tick
        await real(0)
    phonecall.time = types.SimpleNamespace(monotonic=lambda: now)
    phonecall.asyncio = types.SimpleNamespace(**{**vars(asyncio), "sleep": late})
    call.talk._last_frame, detector = now, call.talk._listener._vad
    async def quiet_for(seconds):
        began, heard = now, detector.quiet
        filling = asyncio.create_task(call.talk._fill_gaps())
        await until(lambda: now > began + seconds)
        filling.cancel()
        return now - began, detector.quiet - heard
    passed, heard = await quiet_for(60)
    assert passed - 0.5 < heard <= passed, f"{heard} s of silence heard in {passed} s"
    # A process that stood still is no caller who said nothing.
    tick = 5
    passed, heard = await quiet_for(60)
    assert 0 < heard <= passed / tick * 2 * phonecall.TICK_S + 0.01, f"{heard} s of silence heard in {passed} s"
run(scenario())
`)
}

func TestCallStopsForTheCallerAndAnswersThemInstead(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["Contame.", "Pará."], answers=["Primera frase del cuento largo. Segunda. Tercera. Cuarta frase.", "Paro."])
    await call.talk.start()
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.line.sent)
    await asyncio.sleep(0.3)
    assert call.line.seconds() < 1, f"{call.line.seconds()} s sent in 0.3 s: too far ahead to interrupt"
    await call.hears((SPEECH, 0.1))
    assert call.line.clears == 1
    before = call.line.seconds()
    await asyncio.sleep(0.3)
    assert call.line.seconds() == before, "it talked over the caller"
    await call.hears((SPEECH, 0.4), (QUIET, 0.7))
    await until(lambda: call.line.seconds() > before)
    assert call.asked == ["Contame.", "Pará."] and call.ended == 2, (call.asked, call.ended)
    await call.talk.cleanup()
    assert call.said[1] == ("assistant", "Primera frase del cuento largo."), call.said
    assert call.said[2:] == [("user", "Pará."), ("assistant", "Paro.")], call.said
run(scenario())
`)
}

// A cough, a transcriber that failed, and Factor's own voice coming back from a
// loudspeaker are all nothing the caller said.
func TestCallGoesOnFromTheSameWordAfterANoise(t *testing.T) {
	runCallTest(t, `
async def scenario(noise):
    call = Call(greeting="Hola, soy tu asistente y te escucho.", texts=[noise])
    await call.talk.start()
    await until(lambda: call.line.sent)
    await asyncio.sleep(0.2)
    await call.hears((SPEECH, 0.3), (QUIET, 0.7))
    await until(lambda: call.said)
    assert call.asked == [] and call.line.clears == 1, (call.asked, call.line.clears)
    assert call.said == [("assistant", "Hola, soy tu asistente y te escucho.")], call.said
    assert 1 < call.line.seconds() < 1.6, f"{call.line.seconds()} s sent of a one-second greeting"
    await call.talk.cleanup()
async def all():
    await asyncio.gather(*map(scenario, ("", RuntimeError("no transcriber"), "Soy tu asistente y te escucho")))
run(all())

# Repeating what Factor said, once it has finished, is an answer.
async def confirms():
    call = Call(greeting="¿Reservo la mesa para dos?", texts=["Sí, la mesa para dos."])
    await call.talk.start()
    await until(lambda: call.said)
    await asyncio.sleep(0.6)
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.asked)
    await call.talk.cleanup()
run(confirms())
assert not phonecall.is_echo("Hola", "Hola, soy tu asistente"), "a greeting returned is not an echo"
assert not phonecall.is_echo("Quiero saber el clima", "Hola, soy tu asistente")
`)
}

// People say hello as they pick up. That threw away the opening line, which was
// the answer to it, and they waited five seconds for the model to write another.
func TestCallOpensOverAHello(t *testing.T) {
	runCallTest(t, `
LINE = "Hola, soy Factor, te llamo de parte de Ana por la cena de mañana."

def calling(*texts, read_s=1.0):
    call = Call(greeting=LINE, texts=texts, says_why=True, read_s=read_s)
    call.tts.seconds = 8
    return call

# As it begins: it starts over, before the hello has even been read, and what
# was said is part of what the model is asked next.
async def at_once():
    call = calling("¿Hola? ¿Quién es?", "Ah, sí, decime.")
    await call.talk.start()
    await asyncio.sleep(1)
    await call.hears((SPEECH, 0.6), (QUIET, 0.3), live=True)
    assert call.line.clears == 1, "it talked over the hello"
    before = call.line.seconds()
    await call.hears((QUIET, 0.5), live=True)
    await until(lambda: call.line.seconds() > before, 0.3)
    assert call.said == [], "it waited to read what was only a hello"
    await until(lambda: call.said, 2)
    assert call.asked == [] and call.said == [("user", "¿Hola? ¿Quién es?")], (call.asked, call.said)
    await until(lambda: len(call.said) == 2, 12)
    assert before + 7.9 < call.line.seconds() < before + 8.1, f"{call.line.seconds() - before} s of 8 after the hello"
    await asyncio.sleep(0.6)
    await call.hears((SPEECH, 1), (QUIET, 0.7))
    await until(lambda: call.asked)
    assert call.asked == ["¿Hola? ¿Quién es? Ah, sí, decime."] and not call.talk.cut_short, call.asked
    await call.talk.cleanup()

# Said back to it further on, it goes on from the same word.
async def returned():
    call = calling("Hola.")
    await call.talk.start()
    await asyncio.sleep(2.5)
    await call.hears((SPEECH, 0.3), (QUIET, 0.7), live=True)
    await until(lambda: len(call.said) == 2, 12)
    assert call.asked == [] and 8 <= call.line.seconds() < 8.6, (call.asked, call.line.seconds())
    await call.talk.cleanup()

# More than a hello, or one well into the line, is answered, and the model is
# told that they did not hear the line out.
async def spoke_up(after, spoken, says_why=True):
    call = calling("No, está equivocado.", read_s=0)
    call.talk._says_why = says_why
    await call.talk.start()
    await asyncio.sleep(after)
    await call.hears((SPEECH, spoken), (QUIET, 0.7), live=True)
    await until(lambda: call.asked)
    assert call.asked == ["No, está equivocado."] and call.talk.cut_short, (after, spoken, call.asked)
    await call.talk.cleanup()

# So is a yes to its last words.
async def answers_it():
    call = calling("Sí, soy yo.", read_s=0)
    call.tts.seconds = 2
    await call.talk.start()
    await asyncio.sleep(1.5)
    await call.hears((SPEECH, 0.4), (QUIET, 0.7), live=True)
    await until(lambda: call.asked)
    assert call.asked == ["Sí, soy yo."] and not call.talk.cut_short, (call.asked, call.talk.cut_short)
    await call.talk.cleanup()

# A hello does not hide what was said right before it.
async def hello_after_more():
    call = calling("No, mirá, está equivocado.", "¿Hola?")
    call.think = 5
    await call.talk.start()
    await call.hears((SPEECH, 2.5), (QUIET, 0.7), (SPEECH, 0.3), (QUIET, 0.7))
    await until(lambda: call.asked and call.asked[-1].endswith("¿Hola?"))
    assert call.asked[-1] == "No, mirá, está equivocado. ¿Hola?", call.asked
    await call.talk.cleanup()

async def all():
    await asyncio.gather(at_once(), returned(), spoke_up(0.3, 2.5), spoke_up(5.5, 0.4),
                         spoke_up(0.3, 0.4, says_why=False), answers_it(), hello_after_more())
run(all())
`)
}

// Rendered only once somebody had picked up, the opening line was a second of
// silence and more on a slow machine.
func TestCallOpensWithALineRenderedBeforehand(t *testing.T) {
	runCallTest(t, `
async def scenario():
    voice, ready = Tts(), asyncio.get_running_loop().create_future()
    ready.set_result(bytes([7]) * 32000)
    rehearsed = phonecall.Rehearsed(voice, " Hola, soy Factor. ", ready)
    call = Call(greeting=" Hola, soy Factor. ")
    call.talk._tts = rehearsed
    await call.talk.start()
    await until(lambda: call.said)
    assert voice.pieces == [] and set(b"".join(call.line.sent)) == {7}, "it was rendered twice"
    (what, took), = call.log
    assert what == "first word on the line" and took["after_ms"] < 500, call.log
    assert [a async for a in rehearsed.synthesize("Otra cosa.")] and voice.pieces == ["Otra cosa."]
    await call.talk.cleanup()
    assert voice.closed

    # A line that could not be rendered beforehand is rendered in the call.
    failed = asyncio.get_running_loop().create_future()
    failed.set_result(b"")
    rehearsed = phonecall.Rehearsed(voice, "Hola.", failed)
    assert [a async for a in rehearsed.synthesize("Hola.")] and voice.pieces[-1] == "Hola."
run(scenario())
`)
}

// The transcript is read a third of a second before the sentence is over, and a
// next sentence may begin in between.
func TestCallHearsAWordThatFollowsCloseBehind(t *testing.T) {
	runCallTest(t, `
async def scenario(early):
    call = Call(texts=["Dale.", "No."], think=5, early=early)
    call.talk._listener._vad.sure = 0.12
    await call.talk.start()
    await call.hears((SPEECH, 1), (QUIET, 0.6), (SPEECH, 0.16), (QUIET, 0.8))
    await until(lambda: len(call.asked) == 2)
    assert call.asked[1] == "Dale. No.", call.asked
    first, second = (sum(map(bool, phonecall.array.array("h", pcm))) / 16000 for pcm in call.heard)
    assert abs(first - 1) < 0.01 and abs(second - 0.16) < 0.01, f"{first} s and {second} s read of 1 s and 0.16 s"
    await call.talk.cleanup()
async def all():
    await asyncio.gather(scenario(True), scenario(False))
run(all())
`)
}

// Factor is told which of the voices it has read asked each question. One said
// over its own reply may have the reply in it, so that one says nothing.
func TestCallSaysWhoseVoicesAsked(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["Dale.", "No.", "Pará."], think=0.3, answers=["Uno.", "Esta respuesta dura lo suyo."])
    call.talk._listener._vad.sure = 0.12
    await call.talk.start()
    await call.hears((SPEECH, 1), (QUIET, 0.6), (SPEECH, 0.16), (QUIET, 0.8))
    await until(lambda: len(call.asked) >= 1 and call.asked[-1] == "Dale. No.")
    # The first question was given up on, and its voice asks the second too.
    assert call.voices in (["1", "1 2"], ["1 2"]), call.voices
    await until(lambda: call.talk._voice.audible())
    await call.hears((SPEECH, 1), (QUIET, 0.8))
    await until(lambda: call.asked[-1].endswith("Pará."))
    assert call.voices[-1] == "", call.voices
    await call.talk.cleanup()
run(scenario())
`)
}

// Whatever fails, the caller hears something and the turn is not lost with it.
func TestCallSurvivesWhatFailsAroundIt(t *testing.T) {
	runCallTest(t, `
SORRY = "Perdón, ¿me lo repetís?"
async def asked(**kw):
    broken = kw.pop("broken", ())
    call = Call(**kw)
    call.tts.broken = broken
    await call.talk.start()
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: any(role == "assistant" for role, _ in call.said))
    await call.talk.cleanup()
    return call

async def scenario():
    # One clip that cannot be rendered costs that clip, not the turn behind it.
    first = "Dame un segundo que lo busco."
    call = await asked(texts=["¿Qué hora es?"], answers=[first + " Son las seis de la tarde."], broken=(first,))
    assert call.said[1] == ("assistant", "Son las seis de la tarde."), call.said
    # A reading that failed in the pause is tried again once it is over.
    call = await asked(texts=[RuntimeError("busy"), "Hola."])
    assert call.asked == ["Hola."], call.asked
    # A caller who could not be read is told so.
    call = await asked(texts=[RuntimeError("down"), RuntimeError("down")])
    assert call.asked == [] and call.said == [("assistant", SORRY)], (call.asked, call.said)
    # So is one whose answer broke off, and what they did hear is on record.
    call = await asked(texts=["Contame."], answers=["Primera frase del cuento largo. Segunda. ✂"])
    assert call.said[1] == ("assistant", f"Primera frase del cuento largo. Segunda. {SORRY}"), call.said
run(scenario())

# A noise with words right behind it does not set the old reply going again.
async def noise_then_words():
    call = Call(greeting="Hola, soy tu asistente y te escucho.", texts=["", "Pará."], answers=["Paro."],
                early=False, read_s=0.3)
    await call.talk.start()
    await until(lambda: call.line.sent)
    await call.hears((SPEECH, 0.3), (QUIET, 0.7), (SPEECH, 0.3), (QUIET, 0.7))
    held = len(call.line.sent)
    await until(lambda: call.asked and len(call.line.sent) > held)
    assert {frame[0] for frame in call.line.sent[held:]} == {2}, "the old reply went on over the caller"
    await call.talk.cleanup()
run(noise_then_words())
`)
}

func TestCallKeepsWhatWasAskedBeforeAnyAnswer(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["Quiero que busques", "el clima."], think=0.5)
    await call.talk.start()
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.asked)
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: len(call.asked) == 2)
    assert call.asked[1] == "Quiero que busques el clima.", call.asked
    await until(lambda: call.line.sent)
    await call.talk.cleanup()
    assert [text for role, text in call.said if role == "user"] == ["Quiero que busques", "el clima."], call.said
run(scenario())
`)
}

// A goodbye is heard to the end, and the caller has a moment to add something.
// What they say to it decides: a goodbye back closes the line without another
// one, and anything else is answered with the line still up.
func TestCallEndsOnceItsGoodbyeIsHeard(t *testing.T) {
	runCallTest(t, `
async def farewell(call):
    await call.talk.start()
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.line.sent)
async def over():
    call = Call(texts=["Listo, chau."], answers=["¡Chau, que descanses!☎"])
    await farewell(call)
    await asyncio.sleep(1.5)
    assert call.said[-1] == ("assistant", "¡Chau, que descanses!") and not call.hung_up, "it left no time to add anything"
    await until(lambda: call.hung_up)
    await asyncio.sleep(0.3)
    assert call.hung_up == 1 and len(call.asked) == 1
    await call.talk.cleanup()
async def both():
    call = Call(texts=["Listo, chau.", "Gracias, chau chau.", ""], answers=["¡Chau, que descanses!☎"])
    await farewell(call)
    await until(lambda: len(call.said) == 2)
    await call.hears((SPEECH, 0.6), (QUIET, 0.7))
    await call.hears((SPEECH, 0.3), (QUIET, 0.7))
    await until(lambda: call.hung_up)
    assert call.asked == ["Listo, chau."], f"a goodbye was answered with another: {call.asked}"
    await call.talk.cleanup()
async def more():
    call = Call(texts=["Listo, chau.", "Ah, pará, una cosa más."], answers=["¡Chau, que descanses!☎", "Decime."])
    await farewell(call)
    await until(lambda: len(call.said) == 2)
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.said[-1] == ("assistant", "Decime."))
    await asyncio.sleep(2)
    assert not call.hung_up, "it hung up on a caller who had more to say"
    await call.talk.cleanup()
async def all():
    await asyncio.gather(over(), both(), more())
run(all())
assert phonecall.is_farewell("Tschüss!", "Gern. Tschüss, bis bald!"), "a goodbye in a language of no list"
for more in ("", "No.", "¿Qué?", "Esperá.", "Chau, pero antes decime la hora."):
    assert not phonecall.is_farewell(more, "No hay de qué, chau."), more
`)
}

// The goodbye the agent forgot to act on, and the phone somebody put down.
func TestCallEndsWhenNobodySpeaks(t *testing.T) {
	runCallTest(t, `
phonecall.SILENCE_S = 1.0
async def forgotten():
    call = Call(texts=["Chau.", ""], answers=["Chau."], think=1.5)
    await call.talk.start()
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.said[-1:] == [("assistant", "Chau.")])
    assert not call.hung_up, "it hung up while the caller was owed an answer"
    await call.hears((SPEECH, 0.3), (QUIET, 0.7))
    assert not call.hung_up
    await until(lambda: call.hung_up, 1.5)
    await call.talk.cleanup()
run(forgotten())
`)
}

func TestCallIgnoresTheRoomBehindTheCaller(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["Hola."])
    await call.talk.start()
    # The television is on throughout, well under the caller's voice.
    await call.hears((ROOM, 4))
    assert not call.talk._listener.speaking, "the television was taken for the caller"
    await call.hears((SPEECH, 1), (ROOM, 1))
    await until(lambda: call.asked)
    await call.hears((ROOM, 5))
    assert len(call.heard) == 1 and call.line.clears == 0, (len(call.heard), call.line.clears)
    # Once it is off, a word as quiet as it was is the caller speaking softly.
    await call.hears((QUIET, 5), (ROOM, 0.2))
    assert call.talk._listener.speaking, "a word said softly was not heard"
    await call.talk.cleanup()

    # A noisy line is not a room to be ignored: the caller has not been heard
    # yet, so nothing says the hiss is not what they have to speak over.
    hiss, voice = (phonecall.widen(code * 160, 0)[0] for code in (b"\xd2", b"\xc4"))
    ears = phonecall.Listener(None, None, True, None, None)
    for _ in range(500):
        ears._near(hiss)
    for _ in range(10):
        heard = ears._near(voice)
    assert any(heard), "a caller twice as loud as the line's hiss was taken for the hiss"

    ears = call.talk._listener
    ears._caller = 1000
    ears.know_caller(30000)
    assert ears._caller == 2000, "one slammed door set how loud the caller is"
run(scenario())
`)
}

func TestCallSpeaksAReplyAsItIsWritten(t *testing.T) {
	runCallTest(t, `
def pieces(*writing):
    s = phonecall.Sentences()
    return [p for text in writing for p in s.push(text)] + s.rest()
assert pieces("Son las 6.30 en ", "example.com ahora mismo. ¿Algo", " más? Dale") == \
    ["Son las 6.30 en example.com ahora mismo.", "¿Algo más?", "Dale"], "cut in the wrong place"
assert pieces("Sí. ", "Está abierto hasta las ocho. ", "Andá.") == ["Sí. Está abierto hasta las ocho.", "Andá."]
assert pieces("Ya busco.\n", "Listo.") == ["Ya busco.", "Listo."], "a note waited for the answer"
assert pieces("… ", "--\n") == [], "punctuation was spoken"
long = "una cosa y otra cosa más, " * 8
assert len(pieces(long)) == 1 and pieces(long + "fin")[0].endswith(","), pieces(long + "fin")
`)
}

// The two requests the shell makes of the bridge, over a real connection where
// the interpreter has Patter's HTTP client.
func TestCallReadsTheBridgesStream(t *testing.T) {
	runCallTest(t, `
class Reply:
    ending, status_code = "stop", 200
    def raise_for_status(self): pass
    def json(self): return {"text": "hola"}
    async def aiter_lines(self):
        for delta in ({"role": "assistant"}, {"content": "Son "}, {"content": "las seis."}, {}):
            yield "data: " + json.dumps({"choices": [{"delta": delta, "finish_reason": None if delta else self.ending}]})
            yield ""
        yield "data: [DONE]"
    async def __aenter__(self): return self
    async def __aexit__(self, *exc): pass
class Client:
    def stream(self, method, url, headers, json):
        self.request = url, headers, json
        return Reply()
    async def post(self, url, content, headers):
        self.request = url, headers, content
        return Reply()
async def scenario():
    client = Client()
    words = [w async for w in phonecall.ask_agent(client, "http://b", "tok", "c1", "+15550001111", "¿qué hora es?", "4 5", cut_short=True)]
    assert words == ["Son ", "las seis.", None], words
    Reply.ending = "hang_up"
    words = [w async for w in phonecall.ask_agent(client, "http://b", "tok", "c1", "+15550001111", "¿qué hora es?", "4 5", cut_short=True)]
    assert words == ["Son ", "las seis.", phonecall.HANG_UP, None], words
    url, headers, body = client.request
    assert url == "http://b/v1/chat/completions" and body["stream"] and headers["X-Factor-Call-Id"] == "c1"
    assert headers["X-Factor-Caller"] == "+15550001111"
    assert headers["X-Factor-Voices"] == "4 5" and headers["X-Factor-Opening"] == "cut short", headers
    assert await phonecall.transcribe(client, "http://b", "tok", "c1", b"pcm") == ("hola", "")
    assert client.request[1]["X-Factor-Call-Id"] == "c1"
    assert client.request[0] == "http://b/v1/audio/transcriptions" and client.request[1]["Authorization"] == "Bearer tok"
    Reply.status_code = 403
    try:
        [w async for w in phonecall.ask_agent(client, "http://b", "tok", "c1", "+15559999999", "hola", "", cut_short=False)]
    except phonecall.Refused:
        return
    raise AssertionError("a refusal was taken for an answer")
run(scenario())
`)
}

// A caller the agent will never answer was asked to repeat themselves for as
// long as they stayed on the line.
func TestCallEndsWhenTheAgentRefusesTheCaller(t *testing.T) {
	runCallTest(t, `
async def scenario():
    call = Call(texts=["Hola, me llamo Marta."])
    async def refuse(question, voices):
        raise phonecall.Refused()
        yield
    call.talk._ask = refuse
    await call.talk.start()
    await call.hears((SPEECH, 0.5), (QUIET, 0.7))
    await until(lambda: call.hung_up)
    assert not call.tts.pieces, f"they were asked to repeat themselves: {call.tts.pieces}"
    await call.talk.cleanup()
run(scenario())
`)
}
