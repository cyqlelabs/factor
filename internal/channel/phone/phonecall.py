"""One phone call as a conversation: who is speaking, and what follows from it.

Patter's own pipeline takes turns: it is deaf for the first half second of its
own answer and hands the carrier a whole reply at once, so a caller who goes on
talking is lost and one who interrupts late is talked over. Here the line is
listened to from the first frame to the last, and nothing is sent to it much
before it is heard.

One rule covers interruptions: Factor stops speaking the moment the caller
starts. If what they made was a noise it goes on from the same word, and if it
was words it answers those instead.
"""

import array
import asyncio
import contextlib
import dataclasses
import difflib
import json
import math
import re
import time
import typing

LINE_RATE = 8000  # what a phone network carries
RATE = 16000  # what the detector and the transcribers read
BYTES_PER_S = RATE * 2

# How long the caller has to be quiet before what they said is read, and before
# they are taken to have finished. Reading it early hides the transcription
# inside the pause, at the price of one thrown away each time they go on.
READ_AFTER_S = 0.3
PAUSE_S = 0.65
SENTENCE_MAX_S = 25.0  # Whisper reads thirty seconds at a time
LEAD_IN_S = 0.6  # kept from before the detector was sure

# "Sí" and "no" last about 200 ms down a phone line. A false start costs a
# pause of a fraction of a second, a missed one costs the caller's answer.
SPEECH_MIN_S = 0.12
SPEECH_LIKELY = 0.6

# A television behind the caller must neither hold their sentence open nor stop
# Factor every time it speaks, and a "sí" said under their breath must still be
# heard. So sound is taken for the room only when it is both well under the
# caller's voice and no louder than what the room has been making all along,
# which in a quiet room is nothing.
UNDER_CALLER = 0.3
OVER_ROOM = 3.0
ROOM_S = 2.0  # how long the room takes to be known
ROOM_AT_FIRST = 250.0  # and what it is taken for until then: a television, not loud
# Before the caller has said a word the room is never taken for louder than
# that, or a hiss on the line would keep them from being heard at all.
ATTACK_S, RELEASE_S = 0.03, 0.1  # how fast the level follows the sound

# Some networks, Telnyx among them, send nothing at all while the caller is quiet.
GAP_S = 0.2
TICK_S = 0.1

# How far ahead of the caller's ear audio is sent: enough to ride out the
# network's jitter, little enough that an interruption is heard at once.
LEAD_S = 0.4
FRAME_S = 0.1

# People say hello as they pick up, and the answer to that is the opening line
# of a call Factor placed. So a short sentence begun this early in it does not
# stop it, unless hardly any of the line is left: then it is an answer. Where
# next to nothing of the line had been heard, it starts over.
OPENING_STANDS_S = 5.0
OPENING_LEFT_S = 1.0
HELLO_S = 1.5
FROM_THE_TOP_S = 1.5

# How long after Factor's last word its echo can still be starting.
ECHO_S = 0.5

# How long the caller has after a goodbye to add something before the line closes.
LAST_WORD_S = 1.5
# And how long a line on which nobody says a word is kept: somebody put the phone
# down, or the agent said goodbye and did not hang up.
SILENCE_S = 60.0


def _ulaw_sample(code: int) -> int:
    code = ~code & 0xFF
    size = (((code & 0x0F) << 3) + 0x84 << (code >> 4 & 7)) - 0x84
    return -size if code & 0x80 else size


_ULAW = [_ulaw_sample(code) for code in range(256)]


def widen(ulaw: bytes, last: int) -> tuple[bytes, int]:
    """The line's audio as PCM at RATE, twice its own rate, and its last sample
    for the next frame to go on from."""
    pcm = array.array("h")
    for code in ulaw:
        sample = _ULAW[code]
        pcm.append((last + sample) // 2)
        pcm.append(sample)
        last = sample
    return pcm.tobytes(), last


def loudness(pcm: bytes) -> float:
    samples = array.array("h", pcm)
    return math.sqrt(sum(s * s for s in samples) / max(1, len(samples)))


def detector():
    """Silero, set for a phone line. Loaded per call: it carries state."""
    from getpatter.providers.silero_vad import SileroVAD

    return SileroVAD.for_phone_call(
        activation_threshold=SPEECH_LIKELY, deactivation_threshold=SPEECH_LIKELY - 0.2,
        min_speech_duration=SPEECH_MIN_S, min_silence_duration=READ_AFTER_S)


class Heard(typing.NamedTuple):
    """What a sentence says, and the number Factor knows its voice by."""

    text: str
    voice: str = ""


class Listener:
    """Cuts the line's audio into what the caller said."""

    def __init__(self, vad, read, read_early, started, finished) -> None:
        self._vad, self._read, self._read_early = vad, read, read_early
        self._started, self._finished = started, finished
        self._heard = bytearray()
        self._quiet: float | None = None  # seconds since the caller paused
        self._ended = 0  # how much had been heard by then
        self._reading: asyncio.Task | None = None
        self._level = self._loudest = 0.0
        self._caller = 0.0  # how loud they were at their loudest, once they have spoken
        self._room = ROOM_AT_FIRST
        self.speaking = False

    async def feed(self, pcm: bytes) -> None:
        """Take the line's next moment, silence included."""
        event = await self._vad.process_frame(self._near(pcm), RATE)
        self._heard += pcm
        kind = event.type if event is not None else ""
        if self.speaking:
            self._follow(kind, len(pcm) / BYTES_PER_S)
        elif kind == "speech_start":
            self.speaking, self._loudest = True, self._level
            await self._started()
        else:
            del self._heard[:-int(LEAD_IN_S * BYTES_PER_S)]

    def _follow(self, kind: str, seconds: float) -> None:
        """Keep up with an open sentence, and close it once it is over."""
        if kind == "speech_start":
            self._quiet = None
            self._forget_reading()
        elif kind == "speech_end":
            self._quiet, self._ended = READ_AFTER_S, len(self._heard)
            if self._read_early:
                self._reading = asyncio.create_task(self._read(bytes(self._heard)))
        elif self._quiet is not None:
            self._quiet += seconds
        if self._quiet is not None and self._quiet >= PAUSE_S:
            # A next sentence may have begun too late to keep this one open, so
            # what was heard since the pause stays, and so does the detector.
            self._close("pause", self._ended)
        elif len(self._heard) >= SENTENCE_MAX_S * BYTES_PER_S:
            self._forget_reading()
            self._close("limit", len(self._heard))
            self._vad.reset()

    def _near(self, pcm: bytes) -> bytes:
        """The frame as the detector should hear it: silent when all it holds is
        the room behind the caller."""
        seconds, now = len(pcm) / BYTES_PER_S, loudness(pcm)
        self._level += (now - self._level) * min(1.0, seconds / (ATTACK_S if now > self._level else RELEASE_S))
        if self.speaking:
            self._loudest = max(self._loudest, self._level)
        else:
            self._room += (now - self._room) * min(1.0, seconds / ROOM_S)
        voice = max(self._caller, self._loudest if self.speaking else 0.0)
        room = min(self._room * OVER_ROOM, voice * UNDER_CALLER if voice else ROOM_AT_FIRST * OVER_ROOM)
        return pcm if self._level >= room else bytes(len(pcm))

    def know_caller(self, loudest: float) -> None:
        """Learn how loud the caller is from a sentence that had words in it. One
        sentence raises it no more than twofold, since a door may have slammed in
        the middle of it."""
        self._caller = min(loudest, self._caller * 2) if self._caller else loudest

    def _close(self, why: str, ended: int) -> None:
        reading = asyncio.create_task(self._settle(self._reading, bytes(self._heard[:ended])))
        self._reading, self._quiet, self.speaking = None, None, False
        del self._heard[:ended]
        self._finished(reading, self._loudest, why, ended / BYTES_PER_S)

    async def _settle(self, early: asyncio.Task | None, sentence: bytes) -> Heard:
        """What the early reading made of the sentence, or a second one where
        there was none or it failed."""
        if early is not None:
            with contextlib.suppress(Exception):
                return await early
        return await self._read(sentence)

    def _forget_reading(self) -> None:
        if self._reading is not None:
            self._reading.cancel()
            self._reading = None

    def close(self) -> None:
        self._forget_reading()
        self._heard.clear()


class Voice:
    """What Factor says on the line, sent about as fast as it is heard, so it
    can be stopped at a word and taken up again from there."""

    def __init__(self, sender, bytes_per_s: int, begun) -> None:
        self._sender, self._rate = sender, bytes_per_s
        self._begun = begun  # called once, as the first of it is sent
        self._audio = bytearray()
        self._sent = 0
        self._heard_at = 0.0  # when the caller will have heard all that was sent
        self._more = asyncio.Event()
        self._silent = asyncio.Event()
        self._held = False

    def add(self, audio: bytes) -> int:
        """Queue audio, and say where it begins."""
        begins = len(self._audio)
        self._audio += audio
        self._silent.clear()
        self._more.set()
        return begins

    def audible(self) -> bool:
        """Whether Factor's voice, or its echo, is on the line."""
        return time.monotonic() < self._heard_at + ECHO_S

    def reached(self, begins: int) -> bool:
        """Whether the caller has heard any of what was queued at begins."""
        return self._sent > begins

    def heard(self) -> float:
        """How many seconds of it the caller had heard when it was held."""
        return self._sent / self._rate

    def left(self) -> float:
        return (len(self._audio) - self._sent) / self._rate

    def start_over(self) -> None:
        self._sent = 0

    async def finished(self) -> None:
        """Wait until the caller has heard everything there was to say."""
        if self._sent < len(self._audio):
            await self._silent.wait()
        await asyncio.sleep(max(0.0, self._heard_at - time.monotonic()))

    async def hold(self) -> None:
        """Stop speaking and remember the word."""
        if self._held:
            return
        self._held = True
        unheard = max(0.0, self._heard_at - time.monotonic())
        if unheard:
            self._sent = max(0, self._sent - int(unheard * self._rate) // 2 * 2)
            self._heard_at = time.monotonic()
            await self._sender.send_clear()

    def resume(self) -> None:
        self._held = False
        self._more.set()

    def drop(self) -> None:
        """Give up on what was left to say."""
        self._audio.clear()
        self._sent = 0

    async def run(self) -> None:
        while True:
            if self._held or self._sent >= len(self._audio):
                if not self._held:
                    self._silent.set()
                self._more.clear()
                await self._more.wait()
                continue
            now = time.monotonic()
            self._heard_at = max(self._heard_at, now)
            if self._heard_at - now > LEAD_S:
                await asyncio.sleep(self._heard_at - now - LEAD_S)
                continue
            frame = bytes(self._audio[self._sent:self._sent + int(FRAME_S * self._rate) // 2 * 2])
            self._sent += len(frame)
            self._heard_at += len(frame) / self._rate
            await self._sender.send_audio(frame)
            if self._begun is not None:
                self._begun()
                self._begun = None


class Rehearsed:
    """A call's voice with one line of it rendered beforehand. Rendered once the
    phone has been picked up, an opening line is a second of silence and more."""

    def __init__(self, voice, line: str, audio: asyncio.Task) -> None:
        self._voice, self._line, self._audio = voice, line.strip(), audio

    async def synthesize(self, text: str):
        ready = await asyncio.shield(self._audio) if text == self._line else b""
        if ready:
            yield ready
            return
        async for audio in self._voice.synthesize(text):
            yield audio

    async def close(self) -> None:
        await self._voice.close()


# A sentence's closing punctuation, whatever it is wrapped in, and the space
# after it. A decimal or a domain has no space there and ends nothing.
_SENTENCE_END = re.compile(r"[.!?…]+[\"'”’)\]]*\s+|\n")
_CLAUSE_END = re.compile(r"[,;:]\s+")
_SAYABLE = re.compile(r"\w")
CLAUSE_AFTER = 160
OPENING_MIN = 24  # "Sí." alone is not worth a clip and the gap after it


class Sentences:
    """Cuts a reply into pieces to speak as it is written."""

    def __init__(self) -> None:
        self._text, self._opened = "", False

    def push(self, text: str) -> list[str]:
        self._text += text
        cut = 0
        for end in _SENTENCE_END.finditer(self._text):
            cut = end.end()
        if not cut and len(self._text) > CLAUSE_AFTER:
            for end in _CLAUSE_END.finditer(self._text):
                cut = end.end()
        ended = self._text[:cut].endswith("\n")
        if not cut or (not self._opened and not ended and cut < OPENING_MIN):
            return []
        return self._take(cut)

    def rest(self) -> list[str]:
        return self._take(len(self._text))

    def _take(self, cut: int) -> list[str]:
        piece, self._text = self._text[:cut].strip(), self._text[cut:]
        if not _SAYABLE.search(piece):
            return []
        self._opened = True
        return [piece]


def is_echo(heard: str, saying: str) -> bool:
    """Whether what came down the line is Factor's own voice, back from the
    caller's loudspeaker. Under three words it is taken for the caller, who may
    well answer "hola" with "hola"."""
    words = re.findall(r"\w+", heard.lower())
    if len(words) < 3:
        return False
    matcher = difflib.SequenceMatcher(None, words, re.findall(r"\w+", saying.lower()), autojunk=False)
    return sum(block.size for block in matcher.get_matching_blocks()) >= 0.8 * len(words)


# What people say as they hang up. An answer to it would be a second goodbye.
_FAREWELLS = frozenset(
    "bye goodbye thanks thank you ok okay good night later see too "
    "chau chao adiós adios gracias muchas listo dale bueno hasta luego mañana pronto "
    "igualmente vos tú también buenas noches abrazo beso suerte".split())


def is_farewell(heard: str, goodbye: str) -> bool:
    """Whether the caller only said goodbye back, in words of the list or in
    those of the goodbye itself, whatever its language. Short ones are left out
    of the second: "no" and "qué" are not goodbyes for having been in one."""
    words = set(re.findall(r"\w+", heard.lower()))
    said = {word for word in re.findall(r"\w+", goodbye.lower()) if len(word) > 3}
    return bool(words) and words <= _FAREWELLS | said


@dataclasses.dataclass
class Sentence:
    """One stretch of the caller speaking."""

    reading: asyncio.Task
    loudest: float
    over_us: bool  # it began while Factor's own voice was on the line
    ended: float
    hello: bool  # said to the opening line, which goes on
    voice: str = ""


class Conversation:
    """Runs one call for Patter, which only carries its audio."""

    def __init__(self, *, sender, voice, bytes_per_s, greeting, says_why, picked_up, apology, vad, transcribe,
                 read_early, ask, hang_up, said, log) -> None:
        self.audio_sender = sender
        self._tts, self._greeting, self._apology = voice, greeting, apology
        self._ask, self._hang_up, self._said, self._log = ask, hang_up, said, log
        self._says_why = says_why  # the greeting tells somebody Factor called what for
        self._picked_up = picked_up
        self._voice = Voice(sender, bytes_per_s, self._begun)
        self._listener = Listener(vad, transcribe, read_early, self._started, self._finished)
        self._line = asyncio.Lock()  # frames and the silence put between them
        self._last_sample = 0
        self._last_frame = time.monotonic()
        self._filled = 0.0
        self._sentences: asyncio.Queue = asyncio.Queue()
        self._answering: asyncio.Task | None = None
        self._unanswered = ""  # asked, and not one word of the answer yet
        self._voices: list[str] = []  # who asked it
        self._saying = ""  # what is being spoken, or was last
        self._over_us = False
        self._opening = False  # the greeting is being said, or about to be
        self._hello = False  # what the caller is saying may be no more than that
        self._spoke_up = False  # they said more, and it is yet to be read
        self.cut_short = False  # the greeting was not heard to its end
        self._leaving = False
        self._ending = False  # Factor has said goodbye
        self._hearing = False  # a sentence is being read
        self._last_word = 0.0  # when somebody last said something
        self._tasks: list[asyncio.Task] = []

    # What Patter's stream bridges call.

    async def start(self) -> None:
        self._last_frame = self._last_word = time.monotonic()
        self._tasks = [asyncio.create_task(work) for work in
                       (self._voice.run(), self._fill_gaps(), self._converse(), self._mind_silence())]
        if self._greeting:
            self._opening = True
            self._answering = asyncio.create_task(self._open())

    async def on_audio_received(self, ulaw: bytes) -> None:
        if self._leaving:
            return
        pcm, self._last_sample = widen(ulaw, self._last_sample)
        self._last_frame = time.monotonic()
        async with self._line:
            await self._listener.feed(pcm)

    async def on_mark(self, name: str) -> None:
        return

    async def on_dtmf(self, digit: str) -> None:
        return

    async def leave(self, message: str) -> None:
        """Say one last thing to a line nobody is on, and listen no more."""
        self._leaving = True
        _, *listening = self._tasks
        for task in listening:
            task.cancel()
        await asyncio.gather(*listening, return_exceptions=True)
        await self._stop_answering()
        self._voice.resume()
        await self._announce(message)

    async def cleanup(self) -> None:
        tasks = [t for t in (*self._tasks, self._answering) if t is not None]
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        self._listener.close()
        await self._tts.close()

    # Listening.

    async def _fill_gaps(self) -> None:
        """Stand in for frames the network did not send, or a caller who has
        finished is never seen to have paused, and the room is judged by the
        sound of the caller alone. A tick is as long as it took, which on
        Windows is a tenth more than was asked for, and no longer than two:
        past that it was this process that stood still, not the network."""
        last = time.monotonic()
        while True:
            await asyncio.sleep(TICK_S)
            now = time.monotonic()
            passed, last = min(now - last, 2 * TICK_S), now
            if now - self._last_frame > GAP_S:
                if self._listener.speaking:
                    self._filled += passed
                async with self._line:
                    await self._listener.feed(bytes(int(passed * RATE) * 2))

    async def _started(self) -> None:
        self._over_us = self._voice.audible()
        await self._voice.hold()
        self._hello = (self._says_why and self._opening and not self._spoke_up
                       and self._voice.heard() < OPENING_STANDS_S and self._much_left())

    def _finished(self, reading: asyncio.Task, loudest: float, why: str, seconds: float) -> None:
        self._log("heard a sentence", seconds=round(seconds, 1), ended=why, unsent=round(self._filled, 1),
                  over_us=self._over_us)
        self._filled = 0.0
        hello = self._hello and seconds <= LEAD_IN_S + HELLO_S + READ_AFTER_S
        self._sentences.put_nowait(Sentence(reading, loudest, self._over_us, time.monotonic(), hello))
        if not hello:
            self._spoke_up = True
            return
        # What they said is still being read, which is no reason to keep
        # somebody who has just said hello waiting.
        if self._voice.heard() < FROM_THE_TOP_S:
            self._voice.start_over()
        self._voice.resume()

    async def _converse(self) -> None:
        while True:
            self._hearing = False
            sentences = [await self._sentences.get()]
            self._hearing = True
            while not self._sentences.empty():
                sentences.append(self._sentences.get_nowait())
            read = [await self._text(sentence) for sentence in sentences]
            text = " ".join(filter(None, read))
            if text:
                self._last_word = time.monotonic()
            if self._ending and is_farewell(text, self._saying):
                self._log("the caller said goodbye too")
            elif text and all(s.hello for s in sentences):
                self._log("the caller said hello; going on with the opening")
                await self._said("user", text)
                self._unanswered = f"{self._unanswered} {text}".strip()
                self._voices += [s.voice for s in sentences if s.voice and not s.over_us]
            elif text:
                # Factor's own voice may be in a sentence said over it.
                voices = [s.voice for s in sentences if s.voice and not s.over_us]
                await self._stop_answering()
                # A question given up on may not have got as far as the bridge,
                # and its voices with it.
                self._voices = voices if not self._unanswered else self._voices + voices
                self._unanswered = f"{self._unanswered} {text}".strip()
                self._answering = asyncio.create_task(
                    self._answer(self._unanswered, " ".join(self._voices), text, sentences[-1].ended))
            elif None in read and (self._answering is None or self._answering.done()):
                self._answering = asyncio.create_task(self._announce(self._apology))
            else:
                self._log("the caller said nothing; going on")
            # A sentence already waiting has its own say in whether to go on.
            if not self._listener.speaking and self._sentences.empty():
                self._spoke_up = False
                self._voice.resume()

    async def _text(self, sentence: Sentence) -> str | None:
        """What a sentence says, empty where nobody spoke, or None where that
        could not be found out."""
        try:
            text, sentence.voice = await sentence.reading
        except Exception as exc:  # noqa: BLE001 - the call goes on without it
            self._log("could not transcribe what the caller said", error=repr(exc))
            return None
        text = text.strip()
        if sentence.over_us and is_echo(text, self._saying):
            self._log("heard our own voice back")
            return ""
        if text:
            self._listener.know_caller(sentence.loudest)
        return text

    # Speaking.

    def _begun(self) -> None:
        self._log("first word on the line", after_ms=int((time.monotonic() - self._picked_up) * 1000))

    def _much_left(self) -> bool:
        """Whether the caller has much of what is being said still to hear. None
        of it may have been rendered yet."""
        return not self._voice.heard() or self._voice.left() >= OPENING_LEFT_S

    async def _open(self) -> None:
        await self._announce(self._greeting)
        self._opening = False

    async def _announce(self, line: str) -> None:
        async def writing():
            yield line + "\n"

        await self._speak(writing())

    async def _speak(self, writing, started=lambda: None) -> None:
        """Say a reply as it is written, and report the part of it the caller
        heard once they have heard it or cut it off."""
        sentences, spoken = Sentences(), []
        self._saying = ""

        async def say(piece: str) -> None:
            """Queue one piece. One that cannot be rendered is left out: to give
            up on the reply would end the turn behind it, maybe half way
            through what the caller asked for."""
            self._saying += piece + " "
            begins = None
            try:
                async for audio in self._tts.synthesize(piece):
                    at = self._voice.add(audio)
                    if begins is None:
                        begins = at
                        spoken.append((begins, piece))
                        started()
            except Exception as exc:  # noqa: BLE001 - the rest can still be said
                self._log("could not say part of a reply", error=repr(exc))

        try:
            try:
                async with contextlib.aclosing(writing) as words:
                    async for more in words:
                        self._unanswered = ""
                        if more is HANG_UP:
                            self._ending = True
                            continue
                        for piece in sentences.rest() if more is None else sentences.push(more):
                            await say(piece)
            except Refused:
                self._log("the agent does not answer this caller; hanging up")
                await self._hang_up()
            except Exception as exc:  # noqa: BLE001 - the caller can ask again
                self._log("the reply was cut short", error=repr(exc))
                self._unanswered, self._ending = "", False
                await say(self._apology)
            await self._voice.finished()
        finally:
            self._last_word = time.monotonic()
            heard = [piece for begins, piece in spoken if self._voice.reached(begins)]
            if heard:
                await self._said("assistant", " ".join(heard))

    async def _stop_answering(self) -> None:
        if self._opening:
            self._opening, self.cut_short = False, self._much_left()
        if self._answering is not None:
            self._answering.cancel()
            await asyncio.gather(self._answering, return_exceptions=True)
        self._voice.drop()
        self._ending = False

    async def _answer(self, question: str, voices: str, text: str, ended: float) -> None:
        read = time.monotonic()
        waiting = True

        def started() -> None:
            nonlocal waiting
            if waiting:
                self._log("answering", read_ms=int((read - ended) * 1000),
                          first_sound_ms=int((time.monotonic() - ended) * 1000))
            waiting = False

        await self._said("user", text)
        await self._speak(self._ask(question, voices), started)
        if self._ending:
            await self._end()

    # Hanging up.

    def _busy(self) -> bool:
        """Whether the caller is speaking, or is owed an answer by another task."""
        return (self._listener.speaking or self._hearing or not self._sentences.empty()
                or self._answering not in (None, asyncio.current_task()) and not self._answering.done())

    async def _mind_silence(self) -> None:
        while self._busy() or time.monotonic() - self._last_word < SILENCE_S:
            await asyncio.sleep(TICK_S)
        self._log("nobody has said a word for a while; hanging up")
        await self._hang_up()

    async def _end(self) -> None:
        """Hang up once the caller has had the time to add something."""
        quiet = 0.0
        while quiet < LAST_WORD_S:
            await asyncio.sleep(TICK_S)
            quiet = 0.0 if self._busy() else quiet + TICK_S
        self._log("said goodbye; hanging up")
        await self._hang_up()
        self._ending = False  # the carrier refused, or this task would be gone


class Refused(Exception):
    """The agent will not talk to this caller, however often they ask."""


HANG_UP = object()  # among an answer's words: the call is over once it is heard


async def ask_agent(client, url: str, token: str, call_id: str, caller: str, question: str, voices: str,
                    cut_short: bool):
    """Put a question to the agent and yield its answer as it is written, then
    None once it is complete, with HANG_UP before it where it is a goodbye."""
    async with client.stream(
        "POST", url + "/v1/chat/completions",
        headers={"Authorization": "Bearer " + token, "X-Factor-Call-Id": call_id, "X-Factor-Caller": caller,
                 "X-Factor-Voices": voices, "X-Factor-Opening": "cut short" if cut_short else "heard"},
        json={"model": "factor", "stream": True, "messages": [{"role": "user", "content": question}]},
    ) as reply:
        if reply.status_code == 403:
            raise Refused()
        reply.raise_for_status()
        async for line in reply.aiter_lines():
            data = line.removeprefix("data: ")
            if data == line or data == "[DONE]":
                continue
            choice = json.loads(data)["choices"][0]
            words = choice["delta"].get("content")
            if words:
                yield words
            if choice.get("finish_reason") == "hang_up":
                yield HANG_UP
    yield None


async def transcribe(client, url: str, token: str, call_id: str, pcm: bytes) -> Heard:
    reply = await client.post(url + "/v1/audio/transcriptions", content=pcm,
                              headers={"Authorization": "Bearer " + token, "Content-Type": "audio/pcm",
                                       "X-Factor-Call-Id": call_id})
    reply.raise_for_status()
    heard = reply.json()
    return Heard(heard["text"], heard.get("voice", ""))
