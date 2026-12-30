#!/usr/bin/env python3
"""Factor's local speech server.

The local voice tiers need an OpenAI-compatible speech server, and none that
can be pip-installed exists: Speaches ships as a container or a git checkout,
and Piper's own HTTP server speaks its own dialect. So Factor brings its own —
written to disk on start and run in a private virtualenv, exactly like the
voice shell, with its configuration arriving as one JSON blob in
FACTOR_SPEECH_CONFIG and its boot token on stdin, so no secret is visible in
argv or in the environment.

It implements the routes Factor and Patter call:

  * POST /v1/audio/transcriptions — multipart upload of a 16 kHz mono WAV,
    answered with {"text": ...}; verbose_json also carries per-segment
    avg_logprob.
  * POST /v1/audio/speech — {"model", "input", "voice", "response_format"} and
    an optional "speed" over the configured one, answered with headerless
    24 kHz mono signed 16-bit PCM. Patter hardcodes response_format="pcm" and
    resamples 24 kHz down to the 8 kHz phone band, so anything else arrives at
    the caller's ear transposed.

One more route, POST /v1/audio/voices, answers a WAV upload with one embedding
per person in it, which is what Factor matches voice profiles against. "line"
says whether it came from a microphone or a phone. It is deliberately not "the
embedding of this clip": a clip is whatever the caller's voice-activity
detector kept open, and a patient detector holds one segment across a whole
exchange between two people, so one vector over it belongs to neither of them.
Diarization splits the clip first. The route is served only when need_speaker
is set, off two sherpa-onnx models.

Speech-to-text is one of three engines, chosen by prepare() for the machine and
the language: Parakeet TDT (a transducer — it encodes the audio it was given
rather than a fixed window, which is what makes accuracy affordable on a CPU)
where its 25 languages reach, SenseVoice for Chinese, Cantonese, Japanese and
Korean, which Parakeet does not speak, and faster-whisper everywhere else
(multilingual, so every language Whisper knows). Text-to-speech is Piper (49
language families, and its wheel carries its own espeak-ng, so no system
package has to be installed for any of them).
"""

from __future__ import annotations

import asyncio
import audioop
import io
import json
import math
import os
import shutil
import sys
import threading
import urllib.parse
import wave
from contextlib import asynccontextmanager
from pathlib import Path

# Before any import that can reach onnxruntime, which both speech engines run
# on. It posts the machine to Microsoft as it initializes — OS build, CPU
# model, memory, network type, a persistent device id, and this interpreter's
# path, which carries the user's name — and its own disable_telemetry_events()
# cannot stop that, because the events are logged while the environment is
# being created (microsoft/onnxruntime#25573). Only this, read before
# initialization, keeps the uploader and the device id from existing at all.
# huggingface_hub, which fetches the models, reports what it downloaded unless
# told not to. Factor sets all of these when it spawns this server
# (childproc.NoTelemetry); the defaults are for a run started any other way.
for _switch in ("ORT_DISABLE_TELEMETRY", "HF_HUB_DISABLE_TELEMETRY", "DO_NOT_TRACK"):
    os.environ.setdefault(_switch, "1")

from fastapi import Body, FastAPI, File, Form, Header, HTTPException, UploadFile  # noqa: E402
from fastapi.responses import JSONResponse, Response  # noqa: E402

# ---------------------------------------------------------------- configuration


def log(message: str, **fields: object) -> None:
    extra = " ".join(f"{k}={v}" for k, v in fields.items())
    line = f"[speechserver] {message}"
    if extra:
        line += f" {extra}"
    print(line, file=sys.stderr, flush=True)


def die(message: str) -> None:
    log("fatal: " + message)
    raise SystemExit(2)


def load_config() -> dict:
    raw = os.environ.get("FACTOR_SPEECH_CONFIG")
    if not raw:
        die("FACTOR_SPEECH_CONFIG is not set; the speech server is started by Factor, not by hand")
    try:
        return json.loads(raw)
    except ValueError as exc:
        die(f"FACTOR_SPEECH_CONFIG is not valid JSON: {exc}")


CFG = load_config()

TOKEN = ""  # main sets it from stdin before serving: see read_token
DATA_DIR = Path(CFG.get("data_dir") or ".")
LANGUAGE = (CFG.get("language") or "en").split("-")[0].lower()

STT_ENGINE = (CFG.get("stt_engine") or "whisper").lower()
STT_MODEL = CFG.get("stt_model") or ""
WHISPER_MODEL = CFG.get("whisper_model") or "base"
WHISPER_DEVICE = CFG.get("whisper_device") or "cpu"
WHISPER_COMPUTE = CFG.get("whisper_compute") or "int8"
PIPER_VOICE = CFG.get("piper_voice") or ""

# The pace of the voice, in OpenAI's terms: 1.0 is the pace the voice was built
# at, below it slower, above it faster. Piper's own knob is the reciprocal —
# length_scale, how long each phoneme is held — and it is the one way to change
# the pace without changing the voice: resampling the audio would slow the words
# down and drop the pitch with them.
#
# The range is OpenAI's documented one, and its bottom is the bound that
# matters: a speed of zero or below is a division rather than a slow voice.
MIN_SPEECH_SPEED = 0.25
MAX_SPEECH_SPEED = 4.0


def read_speed(value, default: float) -> float:
    """One speed off the config or off the wire, or default where it is unusable."""
    try:
        speed = float(value)
    except (TypeError, ValueError):
        return default
    if not math.isfinite(speed) or speed <= 0:
        return default
    return min(max(speed, MIN_SPEECH_SPEED), MAX_SPEECH_SPEED)


# What this server speaks at when a request does not name a speed of its own.
SPEECH_SPEED = read_speed(CFG.get("speech_speed"), 1.0)

# Patter's OpenAI TTS adapter resamples 24 kHz to the phone band and nothing
# else, so this rate is a contract rather than a preference.
OUTPUT_RATE = int(CFG.get("output_sample_rate") or 24000)

# Guards against Whisper's habit of inventing speech where there is none. The
# thresholds are deliberately loose: a caller who is cut off mid-word should
# still be heard, and the cost of dropping a real half-word is far lower than
# the cost of handing the agent a sentence nobody said.
MIN_TRANSCRIBE_SECONDS = 0.2
MAX_NO_SPEECH_PROB = 0.6
MIN_AVG_LOGPROB = -1.0
# A segment whose text gzips down by more than this is repetition — "no, no,
# no, no…" — the loop the decoder falls into over music and over a room of
# overlapping speech. It is the one family the two confidence scores miss,
# because the decoder is perfectly confident about every repeated token.
# Whisper's own transcribe() draws the line at the same 2.4.
MAX_COMPRESSION_RATIO = 2.4

# The CPU transcriber of choice. A transducer's cost scales with the audio it
# is handed, where Whisper pays for a thirty-second window per call however
# short the chunk — and Patter calls once a second. int8 keeps it inside small
# machines; the WER cost of the quantization is far below the gap to the
# whisper size a CPU can otherwise afford.
PARAKEET_MODEL = "nemo-parakeet-tdt-0.6b-v3"
PARAKEET_QUANTIZATION = "int8"

# The 25 languages Parakeet TDT 0.6B v3 is trained on (NVIDIA's model card).
# A language outside this set is served by Whisper, whose coverage is ~99.
PARAKEET_LANGUAGES = {
    "bg", "hr", "cs", "da", "nl", "en", "et", "fi", "fr", "de", "el", "hu",
    "it", "lv", "lt", "mt", "pl", "pt", "ro", "ru", "sk", "sl", "es", "sv",
    "uk",
}

# Loaded int8 the model sits around a gigabyte of resident memory, so a small
# machine that could serve whisper base cannot serve this; measured on the
# int8 export at prepare time. Below the bar, whisper base stays the answer.
PARAKEET_MIN_RAM_GB = 4.0

# The CPU transcriber for the East Asian languages Parakeet does not cover:
# FunAudioLLM's SenseVoiceSmall, int8, served by sherpa-onnx. Without it those
# languages fall to Whisper base, the size a CPU can keep up with, which hears
# them badly. Measured on FLEURS, 50 clips a language on a four-core CPU,
# character error rate against whisper base's: Chinese 4.4% to 15.7%, Japanese
# 8.5% to 22.2%, Korean 6.0% to 10.7%, at about a seventh of the time and the
# same half-gigabyte of memory. Cantonese is 6.5%, where Whisper base has no
# token for the language at all and answers with one word on repeat. A GPU
# keeps large-v3-turbo, which hears Japanese and Korean better still.
#
# It runs here rather than through FunASR, the toolkit it comes from: that one
# carries torch, and needs 2.3 GB for the same answers.
SENSEVOICE_MODEL = "sense-voice-small-2024-07-17"
SENSEVOICE_MIN_RAM_GB = 2.0

# What the installer picks it for. The weights know English too, which Parakeet
# serves better; outside these five languages they answer in gibberish.
SENSEVOICE_LANGUAGES = {"zh", "yue", "ja", "ko"}
SENSEVOICE_TRAINED = SENSEVOICE_LANGUAGES | {"en"}

# sherpa-onnx's own export, at a fixed commit so the bytes behind the address
# cannot change under the digests.
SENSEVOICE_SOURCE = (
    "https://huggingface.co/csukuangfj/"
    "sherpa-onnx-sense-voice-zh-en-ja-ko-yue-2024-07-17/resolve/"
    "2365baeacb507f821a0c8120fcee3d484dba7a07/"
)
SENSEVOICE_FILES = {
    "model.int8.onnx": "c71f0ce00bec95b07744e116345e33d8cbbe08cef896382cf907bf4b51a2cd51",
    "tokens.txt": "f449eb28dc567533d7fa59be34e2abca8784f771850c78a47fb731a31429a1dc",
}

# The models behind /v1/audio/voices, both served by sherpa-onnx.
#
# The embedding model turns a stretch of one person's speech into a vector
# Factor matches voice profiles against. The catalogue is the sherpa-onnx
# project's, keyed by its own file name so the config value names exactly what
# gets downloaded; the digests are pinned because "the download finished" and
# "the model is the one this code was written for" are different claims.
#
# The files come from the project's Hugging Face mirror at a fixed commit, not
# from its GitHub release: on 2026-11-19 the release's copies of the two
# 3dspeaker models were replaced in place, under the same names, and every new
# install died on the digest. The commit below still holds the files these
# digests were taken from.
# Only models that have been checked against known same-speaker and
# different-speaker recordings belong here. The two WeSpeaker exports this
# server used to ship — plain CAM++ and its large-margin variant — do not:
# through sherpa-onnx's extractor they score the vendor's own verification
# pairs no better than chance, putting two different people above 0.7 while
# leaving two recordings of one person at 0.2, and they were measured no
# better on this machine's own microphone. Whatever the export disagrees with
# the runtime about, the result is a feature that cannot work, so they are
# gone rather than merely not the default. Anything added here must clear the
# same bar: same-speaker scores strictly above different-speaker ones, tested,
# not assumed from a model card.
SPEAKER_MODELS = {
    # 192 dimensions, ~28 MB. Trained bilingually on a large multi-domain set;
    # the widest margin measured on both the vendor's Mandarin pairs (+0.34)
    # and on real Argentinean Spanish off a USB microphone (+0.41).
    "3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced":
        "aa3cfc16963a10586a9393f5035d6d6b57e98d358b347f80c2a30bf4f00ceba2",
    # 192 dimensions, ~26 MB. Local-and-global feature fusion, steadier on
    # very short utterances; margin +0.32 on the same recordings.
    "3dspeaker_speech_eres2net_sv_en_voxceleb_16k":
        "c59158379255ad66e161679cca6af8d52d51e389e3224ab7d7a7baae295c2db5",
    # 192 dimensions, ~40 MB. English-trained and still separates every pair,
    # which is the reassurance that these models generalise past their
    # training language; the narrowest margin of the three, +0.19.
    "nemo_en_titanet_small":
        "ad4a1802485d8b34c722d2a9d04249662f2ece5d28a7a039063ca22f515a789e",
}
DEFAULT_SPEAKER_MODEL = "3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced"
SPEAKER_SOURCE = (
    "https://huggingface.co/csukuangfj/speaker-embedding-models/resolve/"
    "8be2a75c9ed7a590538b268e46fbb65e1aa9d208/"
)

# Which engines this process serves. A tier that keeps one half in the cloud
# must not pay for the other half's weights or memory: the flags follow the
# tier, and an engine that is not asked for is neither loaded nor waited on.
NEED_STT = bool(CFG.get("need_stt"))
NEED_TTS = bool(CFG.get("need_tts")) and bool(PIPER_VOICE)
NEED_SPEAKER = bool(CFG.get("need_speaker"))
SPEAKER_MODEL = CFG.get("speaker_model") or DEFAULT_SPEAKER_MODEL
if NEED_SPEAKER and SPEAKER_MODEL not in SPEAKER_MODELS:
    die(f"unknown speaker_model {SPEAKER_MODEL!r} (want one of {', '.join(SPEAKER_MODELS)})")
SPEAKER_MODEL_FILE = f"{SPEAKER_MODEL}.onnx"
SPEAKER_MODEL_URL = SPEAKER_SOURCE + urllib.parse.quote(SPEAKER_MODEL_FILE)
SPEAKER_MODEL_SHA256 = SPEAKER_MODELS.get(SPEAKER_MODEL, "")

# The segmentation half: pyannote's segmentation-3.0, exported to ONNX by the
# sherpa-onnx project. It is what answers "how many people are in this
# recording, and when was each of them talking" — the question an embedding
# alone cannot answer, because one vector over two voices is neither of them.
# Without it two people holding a conversation collapse into whichever profile
# their mixture lands nearest.
SEGMENT_MODEL_DIR = "sherpa-onnx-pyannote-segmentation-3-0"
SEGMENT_MODEL_URL = (
    "https://github.com/k2-fsa/sherpa-onnx/releases/download/"
    f"speaker-segmentation-models/{SEGMENT_MODEL_DIR}.tar.bz2"
)
SEGMENT_MODEL_SHA256 = "24615ee884c897d9d2ba09bb4d30da6bb1b15e685065962db5b02e76e4996488"

# Diarization knobs. min_duration_on drops a blip too short to be anybody;
# min_duration_off keeps one person's two sentences from becoming two turns
# across a breath. The clustering threshold decides how far apart two
# stretches of speech have to sit to be different people — with num_clusters
# at -1 the count is discovered rather than assumed, which is the only honest
# setting for a room whose occupancy nobody declared.
DIARIZE_MIN_ON = 0.3
DIARIZE_MIN_OFF = 0.5
DIARIZE_THRESHOLD = 0.5

# How much speech of their own a track needs before it counts as a person.
# The segmentation model reports concurrent tracks, and on a short recording
# it routinely opens a second one wholly inside the first: a hypothesis about
# overlap rather than somebody else in the room. Such a track never speaks
# alone, and taking it at face value is worse than ignoring it — subtracting
# its range from the speaker it sits inside punches a hole through the middle
# of the one voice that is really there, and the two disconnected fragments
# left behind embed as nobody.
DIARIZE_MIN_EXCLUSIVE = 0.3

# ------------------------------------------------------------------- the models

_stt = None
_tts = None
_speaker = None
_diarizer = None
_stt_lock = threading.Lock()
_tts_lock = threading.Lock()
_speaker_lock = threading.Lock()


def load_models() -> None:
    """Load the engines this tier asked for before the server reports itself
    healthy.

    Factor waits on /health before it starts the voice shell, so paying the
    load here is what keeps the first call of the day from opening with a
    twenty-second silence while a model is read off disk."""
    global _stt, _tts, _speaker, _diarizer

    if NEED_STT:
        _stt = load_stt()

    if NEED_TTS:
        from piper import PiperVoice

        onnx = DATA_DIR / "piper" / f"{PIPER_VOICE}.onnx"
        if not onnx.exists():
            die(f"the Piper voice {PIPER_VOICE} is not downloaded ({onnx})")
        log("loading text-to-speech", voice=PIPER_VOICE)
        _tts = PiperVoice.load(str(onnx))

    if NEED_SPEAKER:
        import sherpa_onnx

        model = DATA_DIR / "speaker" / SPEAKER_MODEL_FILE
        if not model.exists():
            die(f"the speaker model is not downloaded ({model})")
        log("loading speaker embedding", model=SPEAKER_MODEL_FILE)
        _speaker = sherpa_onnx.SpeakerEmbeddingExtractor(
            sherpa_onnx.SpeakerEmbeddingExtractorConfig(
                model=str(model), num_threads=1, provider="cpu"))
        _diarizer = load_diarizer(model)

    log("ready", stt=stt_name() if NEED_STT else "disabled", tts=PIPER_VOICE if NEED_TTS else "disabled",
        speaker=SPEAKER_MODEL_FILE if NEED_SPEAKER else "disabled",
        diarization="on" if _diarizer is not None else "off", rate=OUTPUT_RATE)


def load_stt():
    if STT_ENGINE == "parakeet":
        stt = load_parakeet(STT_MODEL or PARAKEET_MODEL)
        # The speech detector that gates the transducer, warmed here so the
        # first utterance of the day does not pay for its session.
        get_vad_model()
        return stt
    if STT_ENGINE == "sensevoice":
        stt = load_sensevoice()
        get_vad_model()
        return stt
    from faster_whisper import WhisperModel

    log("loading speech-to-text", model=WHISPER_MODEL, device=WHISPER_DEVICE, compute=WHISPER_COMPUTE)
    return WhisperModel(
        WHISPER_MODEL,
        device=WHISPER_DEVICE,
        compute_type=WHISPER_COMPUTE,
        download_root=str(DATA_DIR / "whisper"),
    )


def load_diarizer(embedding_model: Path):
    """The diarizer, or None where its model is missing or refuses to load.

    Absence is survivable and must not take the server down: without it a
    recording is read as one voice, which is what this server did before
    diarization existed. It is worth a loud line, though — the failure it
    leaves behind is two people answering as one, which reads as a speaker
    identification bug rather than a missing model."""
    import sherpa_onnx

    segmentation = DATA_DIR / "speaker" / SEGMENT_MODEL_DIR / "model.onnx"
    if not segmentation.exists():
        log("no segmentation model; every recording will be read as one voice",
            expected=str(segmentation))
        return None
    try:
        config = sherpa_onnx.OfflineSpeakerDiarizationConfig(
            segmentation=sherpa_onnx.OfflineSpeakerSegmentationModelConfig(
                pyannote=sherpa_onnx.OfflineSpeakerSegmentationPyannoteModelConfig(
                    model=str(segmentation)),
                num_threads=2, provider="cpu"),
            embedding=sherpa_onnx.SpeakerEmbeddingExtractorConfig(
                model=str(embedding_model), num_threads=2, provider="cpu"),
            clustering=sherpa_onnx.FastClusteringConfig(
                num_clusters=-1, threshold=DIARIZE_THRESHOLD),
            min_duration_on=DIARIZE_MIN_ON, min_duration_off=DIARIZE_MIN_OFF)
        if not config.validate():
            log("the diarization config was rejected; reading every recording as one voice")
            return None
        log("loading speaker diarization", model=SEGMENT_MODEL_DIR)
        return sherpa_onnx.OfflineSpeakerDiarization(config)
    except Exception as err:  # noqa: BLE001 - any failure here is survivable
        log("speaker diarization failed to load; reading every recording as one voice",
            error=str(err))
        return None


def stt_name() -> str:
    if STT_ENGINE == "parakeet":
        return STT_MODEL or PARAKEET_MODEL
    if STT_ENGINE == "sensevoice":
        return SENSEVOICE_MODEL
    return WHISPER_MODEL


def load_parakeet(model: str):
    """Load (downloading if needed) the transducer, ready to transcribe.

    with_timestamps() is not about timestamps: it is the adapter that carries
    per-token log-probabilities, which is what lets a transducer answer
    verbose_json with a real avg_logprob instead of a made-up one — Patter
    turns that number into the confidence it acts on."""
    import onnx_asr
    from onnx_asr.utils import ModelLoadingError

    log("loading speech-to-text", engine="parakeet", model=model, quantization=PARAKEET_QUANTIZATION)
    # The directory is deliberately not created first: onnx-asr reads one that
    # already exists as "the weights are here" and switches itself offline, so
    # a target made in advance is a model that never downloads. A download cut
    # short leaves exactly that state behind — a directory that exists and
    # cannot be loaded from — so it is cleared and fetched again rather than
    # reported as a missing file for good.
    target = DATA_DIR / "parakeet" / model
    try:
        return onnx_asr.load_model(model, str(target), quantization=PARAKEET_QUANTIZATION).with_timestamps()
    except ModelLoadingError:
        if not target.exists():
            raise
        log("the transducer on disk is incomplete; downloading it again", model=model)
        shutil.rmtree(target)
        return onnx_asr.load_model(model, str(target), quantization=PARAKEET_QUANTIZATION).with_timestamps()


def load_sensevoice():
    """Load (downloading if needed) SenseVoice, ready to transcribe.

    The language is told rather than detected, since this server is configured
    for one."""
    import sherpa_onnx

    log("loading speech-to-text", engine="sensevoice", model=SENSEVOICE_MODEL)
    if LANGUAGE not in SENSEVOICE_TRAINED:
        log("sensevoice is not trained on this language; expect nonsense", language=LANGUAGE)
    target = DATA_DIR / "sensevoice" / SENSEVOICE_MODEL
    for name, digest in SENSEVOICE_FILES.items():
        if not (target / name).exists():
            fetch_pinned(SENSEVOICE_SOURCE + name, target / name, digest, "transcription model")
    return sherpa_onnx.OfflineRecognizer.from_sense_voice(
        model=str(target / "model.int8.onnx"),
        tokens=str(target / "tokens.txt"),
        language=LANGUAGE if LANGUAGE in SENSEVOICE_TRAINED else "auto",
        # Numbers as digits and sentences with punctuation, as Whisper and
        # Parakeet write them.
        use_itn=True,
        num_threads=min(4, os.cpu_count() or 1),
    )


@asynccontextmanager
async def lifespan(_: FastAPI):
    await asyncio.to_thread(load_models)
    yield


app = FastAPI(title="factor-speech", docs_url=None, redoc_url=None, lifespan=lifespan)


def authorize(header: str | None) -> None:
    """Check the boot secret Factor shares with its own children.

    The scheme is required: without it a bare token would authenticate, and so
    would a header that merely happened to equal the token."""
    if not TOKEN:
        return
    if not header or not header.startswith("Bearer "):
        raise HTTPException(status_code=401, detail="unauthorized")
    if header[len("Bearer "):] != TOKEN:
        raise HTTPException(status_code=401, detail="unauthorized")


# --------------------------------------------------------------------- routes


@app.get("/health")
def health() -> JSONResponse:
    ready = ((_stt is not None or not NEED_STT) and (_tts is not None or not NEED_TTS)
             and (_speaker is not None or not NEED_SPEAKER))
    return JSONResponse({"status": "ok" if ready else "loading"}, status_code=200 if ready else 503)


@app.get("/v1/models")
def models() -> dict:
    """The catalogue Factor's startup probe reads to tell that we are alive."""
    listed = []
    if NEED_STT:
        owner = {"parakeet": "onnx-asr", "sensevoice": "sherpa-onnx"}.get(STT_ENGINE, "faster-whisper")
        listed.append({"id": stt_name(), "object": "model", "owned_by": owner})
    if NEED_TTS:
        listed.append({"id": PIPER_VOICE, "object": "model", "owned_by": "piper"})
    return {"object": "list", "data": listed}


@app.post("/v1/audio/transcriptions")
def transcriptions(
    file: UploadFile = File(...),
    model: str = Form(default=""),
    language: str = Form(default=""),
    response_format: str = Form(default="json"),
    authorization: str | None = Header(default=None),
):
    """Transcribe one buffered chunk of call audio.

    Patter uploads roughly a second of 16 kHz mono WAV at a time, so this runs
    on the critical path of the conversation: it has to come back in well under
    the length of the audio it was handed."""
    authorize(authorization)
    if _stt is None:
        raise HTTPException(status_code=503, detail="no speech-to-text engine is loaded on this server")

    raw = file.file.read()
    # An empty upload is a hang-up racing the last chunk, not an error.
    if not raw:
        return {"text": ""}
    # Whisper invents speech when handed a sliver of audio — a trailing buffer
    # flushed at end-of-utterance comes back as "thanks for watching!" and
    # reaches the agent as though the caller had said it. Below a fifth of a
    # second there is nothing a caller could have said anyway.
    duration = wav_duration(raw)
    if duration < MIN_TRANSCRIBE_SECONDS:
        return {"text": ""}

    # The model name on the wire names the protocol, not the weights, which are
    # whichever ones Factor installed.
    if STT_ENGINE in ("parakeet", "sensevoice"):
        decode = transcribe_parakeet if STT_ENGINE == "parakeet" else transcribe_sensevoice
        with _stt_lock:
            text, avg_logprob = decode(raw)
        if response_format != "verbose_json":
            return {"text": text}
        # SenseVoice scores nothing, and a segment without the field is taken
        # at its word: better than a number nobody computed.
        scored = {} if avg_logprob is None else {"avg_logprob": avg_logprob}
        return {
            "task": "transcribe",
            "language": language or LANGUAGE,
            "duration": duration,
            "text": text,
            # One segment for the whole utterance: these engines decode the
            # chunk they were given, and the fields are only read per upload
            # anyway. avg_logprob, where there is one, is real
            # — the mean of the decoder's own token log-probabilities — and
            # no_speech_prob is the one Whisper-ism with no equivalent here:
            # silence comes back as no text (an empty list, not a segment),
            # so a segment that exists was heard.
            "segments": [] if not text else [{
                "id": 0,
                "start": 0.0,
                "end": duration,
                "text": text,
                "no_speech_prob": 0.0,
                **scored,
            }],
        }

    # Handed samples rather than the file: given a file, faster-whisper decodes
    # it through PyAV, whose version it leaves open, and PyAV 19 dropped an
    # argument it passes — every transcription failed on a new install, behind
    # a health check that said ok. What arrives here is always a WAV, which
    # this server reads for itself.
    waveform = wav_to_float32(raw)
    with _stt_lock:
        segments, info = _stt.transcribe(
            waveform,
            language=(language or LANGUAGE) or None,
            # The same defence one layer down: drop anything that is not
            # speech before the decoder gets a chance to imagine words for it.
            vad_filter=True,
            condition_on_previous_text=False,
        )
        segments = [s for s in segments if not is_hallucination(s)]

    text = " ".join(segment.text for segment in segments).strip()
    if response_format != "verbose_json":
        return {"text": text}
    return {
        "task": "transcribe",
        "language": getattr(info, "language", language or LANGUAGE),
        "duration": getattr(info, "duration", 0.0),
        "text": text,
        "segments": [
            {
                "id": index,
                "start": segment.start,
                "end": segment.end,
                "text": segment.text,
                "avg_logprob": segment.avg_logprob,
                "no_speech_prob": segment.no_speech_prob,
            }
            for index, segment in enumerate(segments)
        ],
    }


@app.post("/v1/audio/speech")
def speech(payload: dict = Body(...), authorization: str | None = Header(default=None)):
    """Synthesise one agent reply.

    Piper renders at its voice's own rate — 22.05 kHz for the medium voices —
    and the caller is promised 24 kHz, so everything is resampled on the way
    out. Skipping that lands every voice about nine percent flat."""
    authorize(authorization)
    if _tts is None:
        raise HTTPException(status_code=503, detail="no text-to-speech voice is loaded on this server")

    text = (payload.get("input") or "").strip()
    response_format = payload.get("response_format") or "pcm"
    if not text:
        raise HTTPException(status_code=400, detail="input is required")

    speed = read_speed(payload.get("speed"), SPEECH_SPEED)

    with _tts_lock:
        pcm, rate, width, channels = synthesize(text, speed)

    if rate != OUTPUT_RATE:
        pcm, _ = audioop.ratecv(pcm, width, channels, rate, OUTPUT_RATE, None)
    if channels != 1:
        pcm = audioop.tomono(pcm, width, 0.5, 0.5)

    if response_format == "wav":
        return Response(content=wav_container(pcm, OUTPUT_RATE, width), media_type="audio/wav")
    # "pcm" is what Patter asks for: headerless signed 16-bit little-endian.
    return Response(content=pcm, media_type="audio/pcm")


@app.post("/v1/audio/voices")
def voices(
    file: UploadFile = File(...),
    line: str = Form(default="microphone"),
    authorization: str | None = Header(default=None),
):
    """Every distinct voice in one recording, each with its own embedding.

    This is deliberately not "the embedding of this clip". A clip is whatever
    the caller's voice-activity detector kept open, and a patient detector
    holds one segment across a whole exchange between two people — so one
    vector over it is a blend belonging to neither, and answering with it
    hands both speakers the same identity. Diarization is what turns the clip
    into stretches of one person each; the embedding is computed per stretch,
    over that person's speech alone.

    Two properties matter to the caller and are guaranteed here: the voices
    come back in the order they first spoke, so the one who opened the
    recording is first, and any stretch where two people talked at once is
    left out of both their embeddings. Overlapped audio is the classic way a
    voice profile gets quietly poisoned.

    A microphone's voices carry a second embedding, "phoned_embedding", of the
    same speech as a phone would have carried it: it is what lets somebody
    known at the microphone be recognized on a call.

    A recording with no speech in it answers an empty list rather than an
    error: the caller treats that as "could not tell", which is the truth."""
    authorize(authorization)
    if _speaker is None:
        raise HTTPException(status_code=503, detail="no speaker model is configured")

    raw = file.file.read()
    if not raw or wav_duration(raw) < MIN_TRANSCRIBE_SECONDS:
        return {"voices": [], "model": SPEAKER_MODEL, "dim": _speaker.dim}
    waveform = wav_to_float32(raw)
    spans = diarize(waveform)
    found = []
    for start, end, speech in spans:
        if len(speech) < int(MIN_TRANSCRIBE_SECONDS * 16000):
            continue
        phoned = phone_band(speech)
        voice = {
            "start": round(start, 3),
            "end": round(end, 3),
            # What the vector was actually computed over, which is not
            # end-start: the silences between this person's sentences, and
            # anything another voice was in, have been taken out. It is the
            # number a caller's "enough voice to name somebody" bar belongs
            # against.
            "seconds": round(len(speech) / 16000, 3),
            "embedding": embed_speech(phoned if line == "phone" else speech),
        }
        if line != "phone":
            voice["phoned_embedding"] = embed_speech(phoned)
        found.append(voice)
    return {"voices": found, "model": SPEAKER_MODEL, "dim": _speaker.dim}


def phone_band(speech):
    """Speech with nothing left above what a phone line carries. A call's audio
    goes through it too, for the mirror image that doubling its sample rate
    left up there."""
    import numpy as np

    spectrum = np.fft.rfft(speech)
    hertz = np.fft.rfftfreq(len(speech), 1 / 16000)
    return np.fft.irfft(spectrum * np.clip((4000 - hertz) / 300, 0, 1), len(speech)).astype(np.float32)


def embed_speech(speech) -> list[float]:
    """One stretch of a single person's speech as a vector."""
    with _speaker_lock:
        stream = _speaker.create_stream()
        stream.accept_waveform(sample_rate=16000, waveform=speech)
        stream.input_finished()
        return [float(x) for x in _speaker.compute(stream)]


def diarize(waveform):
    """Split a recording into one span of speech per person.

    Returns (start, end, samples) per speaker, ordered by who spoke first,
    where samples is that person's speech with the gaps and every overlap with
    somebody else removed. Without a diarizer the whole recording is one span,
    which is what this server answered before it had one.

    A track only counts as a person if it says something nobody else was
    saying at the time. That test is what keeps the segmentation model's
    concurrent-track hypotheses from being read as extra people, and — more
    important — what keeps them from damaging the speaker who is really
    there."""
    import numpy as np

    if _diarizer is None:
        return [(0.0, len(waveform) / 16000, waveform)]
    with _speaker_lock:
        result = _diarizer.process(waveform)
    segments = result.sort_by_start_time()
    if not segments:
        return []

    # Speaker labels are sparse — a two-person recording can come back as 0
    # and 3 — so group by the label rather than by counting.
    order, spans = [], {}
    for seg in segments:
        if seg.speaker not in spans:
            order.append(seg.speaker)
            spans[seg.speaker] = []
        spans[seg.speaker].append((seg.start, seg.end))

    alone = exclusive_speech(order, spans, order)
    real = [who for who in order if span_seconds(alone[who]) >= DIARIZE_MIN_EXCLUSIVE]
    if not real:
        # Every track sits on top of every other: nobody spoke alone. Rather
        # than answer with nobody, take the longest whole and call it one
        # voice, which is what this recording most likely is.
        longest = max(order, key=lambda who: span_seconds(spans[who]))
        real, alone = [longest], {longest: spans[longest]}
    elif len(real) < len(order):
        # Recompute against the survivors alone, so a discarded track stops
        # taking audio away from the people who did speak.
        alone = exclusive_speech(real, spans, real)

    out = []
    for who in order:
        kept = alone.get(who) if who in real else None
        if not kept:
            continue
        samples = np.concatenate([
            waveform[int(a * 16000):int(b * 16000)] for a, b in kept
        ])
        out.append((spans[who][0][0], spans[who][-1][1], samples))
    return out


def exclusive_speech(subjects, spans, against):
    """What each subject said while none of `against` was talking."""
    out = {}
    for who in subjects:
        others = [iv for other in against if other != who for iv in spans[other]]
        out[who] = [iv for own in spans[who] for iv in subtract(own, others)]
    return out


def span_seconds(intervals) -> float:
    return sum(b - a for a, b in intervals)


def subtract(span: tuple[float, float], others: list[tuple[float, float]]):
    """span minus every interval in others — what only this person said."""
    pieces = [span]
    for lo, hi in others:
        rest = []
        for a, b in pieces:
            if hi <= a or lo >= b:
                rest.append((a, b))
                continue
            if a < lo:
                rest.append((a, min(lo, b)))
            if b > hi:
                rest.append((max(hi, a), b))
        pieces = rest
    return [(a, b) for a, b in pieces if b > a]


def wav_duration(raw: bytes) -> float:
    """Length of an uploaded WAV in seconds, 0 if it cannot be read."""
    try:
        with wave.open(io.BytesIO(raw), "rb") as wav:
            return wav.getnframes() / float(wav.getframerate() or 1)
    except (wave.Error, EOFError):
        return 0.0


def is_hallucination(segment) -> bool:
    """Reject a segment the decoder did not really hear a person say.

    Three signals, and each catches what the others cannot. no_speech_prob
    catches the confident-sounding phrase invented over silence; avg_logprob
    catches the mumbling that comes back from line noise; and the compression
    ratio catches the repetition loop, which the first two wave through
    because the decoder means every word of it. None is worth putting in front
    of the model as though the caller had said it."""
    if getattr(segment, "no_speech_prob", 0.0) > MAX_NO_SPEECH_PROB:
        return True
    if getattr(segment, "compression_ratio", 0.0) > MAX_COMPRESSION_RATIO:
        return True
    return getattr(segment, "avg_logprob", 0.0) < MIN_AVG_LOGPROB


def wav_to_float32(raw: bytes):
    """One uploaded WAV as 16 kHz mono float32, whatever shape it arrived in.

    Patter uploads 16 kHz mono PCM16, but this server is also reachable by
    the PC voice channel and by hand, so normalize rather than assume."""
    import numpy as np

    with wave.open(io.BytesIO(raw), "rb") as wav:
        rate = wav.getframerate()
        channels = wav.getnchannels()
        width = wav.getsampwidth()
        frames = wav.readframes(wav.getnframes())
    if width != 2:
        frames = audioop.lin2lin(frames, width, 2)
    if channels != 1:
        frames = audioop.tomono(frames, 2, 0.5, 0.5)
    if rate != 16000:
        frames, _ = audioop.ratecv(frames, 2, 1, rate, 16000, None)
    return np.frombuffer(frames, dtype=np.int16).astype(np.float32) / 32768.0


def get_vad_model():
    """The Silero speech detector faster-whisper ships, loaded once."""
    from faster_whisper.vad import get_vad_model as load

    return load()


def speech_span(waveform):
    """Where the speech in a recording is: (first sample, last sample), or
    None when the detector found nobody talking.

    This is the speech classifier the transducer otherwise lacks. Whisper's
    path runs Silero under vad_filter=True and scores what the decoder heard;
    Parakeet decodes whatever it is handed and returns text, and the length
    bar in front of it measures the recording, not whether anyone spoke in
    it. A cough, a door, a burst of typing loud enough to open the caller's
    detector all reach the decoder — and a transducer emitting nothing over
    clean silence says nothing about what it emits over those. The same
    detector, the same defaults, one layer up.

    The span is the first speech chunk's start to the last one's end, with
    the pauses between kept: a desktop utterance closes on two seconds of
    silence and opens with a third of pre-roll, which is a third to a half
    of a short recording the transducer no longer has to encode."""
    from faster_whisper.vad import get_speech_timestamps

    chunks = get_speech_timestamps(waveform)
    if not chunks:
        return None
    return chunks[0]["start"], chunks[-1]["end"]


def transcribe_parakeet(raw: bytes) -> tuple[str, float]:
    """One buffered chunk through the transducer.

    Returns the text and the mean of the decoder's per-token
    log-probabilities. is_hallucination deliberately does not apply here: its
    thresholds are tuned to Whisper's decoder, whose habit of inventing
    speech over silence is the thing being defended against — a transducer
    handed silence emits no tokens at all. What it is defended by instead is
    speech_span: nothing reaches the decoder that the speech detector did not
    hear a person in."""
    waveform = wav_to_float32(raw)
    span = speech_span(waveform)
    if span is None:
        return "", 0.0
    waveform = waveform[span[0]:span[1]]

    result = _stt.recognize(waveform, sample_rate=16000)
    logprobs = result.logprobs or []
    avg = sum(logprobs) / len(logprobs) if logprobs else 0.0
    return result.text.strip(), avg


def transcribe_sensevoice(raw: bytes) -> tuple[str, None]:
    """One buffered chunk through SenseVoice.

    Behind the same speech detector as the transducer, and for the same
    reason: handed a cough or a door it answers with a word, or with a full
    stop and nothing else, which is not an utterance either. It also tags what
    it heard (a cough, a sneeze, a breath), and that tag is not used: a
    sentence with a cough beside it is tagged as the cough. There is no score
    to go with the text, so the second half is None."""
    waveform = wav_to_float32(raw)
    span = speech_span(waveform)
    if span is None:
        return "", None
    stream = _stt.create_stream()
    stream.accept_waveform(16000, waveform[span[0]:span[1]])
    _stt.decode_stream(stream)
    text = stream.result.text.strip()
    return text if any(c.isalnum() for c in text) else "", None


def synthesize(text: str, speed: float = 1.0) -> tuple[bytes, int, int, int]:
    """Render text through Piper at speed, returning raw PCM and its shape."""
    syn_config = None
    if speed != 1.0:
        from piper import SynthesisConfig

        # Against the voice's own pace rather than against 1.0: a voice whose
        # config holds it back stays held back, and speed moves it from there.
        syn_config = SynthesisConfig(length_scale=_tts.config.length_scale / speed)
    pcm = bytearray()
    rate, width, channels = OUTPUT_RATE, 2, 1
    for chunk in _tts.synthesize(text, syn_config=syn_config):
        pcm.extend(chunk.audio_int16_bytes)
        rate, width, channels = chunk.sample_rate, chunk.sample_width, chunk.sample_channels
    return bytes(pcm), rate, width, channels


def wav_container(pcm: bytes, rate: int, width: int) -> bytes:
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wav:
        wav.setnchannels(1)
        wav.setsampwidth(width)
        wav.setframerate(rate)
        wav.writeframes(pcm)
    return buf.getvalue()


# ------------------------------------------------------------------- preparing

# Piper publishes every voice it has in one catalogue. Reading it at install
# time is what lets Factor speak a language without shipping a table that goes
# stale the moment Piper adds a voice.
VOICES_CATALOGUE = "https://huggingface.co/rhasspy/piper-voices/resolve/main/voices.json?download=true"

# Preference order when a language has several voices. Medium is the sweet spot
# — 48 of Piper's 49 language families have one, at about 63 MB — and the
# smaller tiers keep the one that does not (and any low-memory machine) served.
QUALITY_ORDER = ("medium", "low", "x_low", "high")

# Where a language has an obvious reference voice, name it: the catalogue's own
# ordering would otherwise break ties on file size, which is noise. Anything not
# listed — the long tail this design exists to serve — is resolved from the
# catalogue, and a name that ever leaves it falls through to the same path.
PREFERRED_VOICES = {
    # A bare language picks the locale most of its speakers expect, rather than
    # whichever one the catalogue happens to list first.
    "en": "en_US-lessac-medium",
    "en_US": "en_US-lessac-medium",
    "en_GB": "en_GB-alba-medium",
    "es": "es_ES-davefx-medium",
    "es_ES": "es_ES-davefx-medium",
    "es_MX": "es_MX-ald-medium",
    "fr": "fr_FR-siwis-medium",
    "fr_FR": "fr_FR-siwis-medium",
    "de": "de_DE-thorsten-medium",
    "de_DE": "de_DE-thorsten-medium",
    "it": "it_IT-serena-medium",
    "it_IT": "it_IT-serena-medium",
    "pt": "pt_BR-faber-medium",
    "pt_BR": "pt_BR-faber-medium",
    "nl": "nl_NL-mls-medium",
    "nl_NL": "nl_NL-mls-medium",
    "pl": "pl_PL-darkman-medium",
    "pl_PL": "pl_PL-darkman-medium",
    "ru": "ru_RU-irina-medium",
    "ru_RU": "ru_RU-irina-medium",
    "zh": "zh_CN-huayan-medium",
    "zh_CN": "zh_CN-huayan-medium",
}


def fetch_catalogue() -> dict:
    import urllib.request

    with urllib.request.urlopen(VOICES_CATALOGUE, timeout=60) as response:
        return json.loads(response.read().decode())


def resolve_voice(language: str, catalogue: dict) -> str | None:
    """Pick the best Piper voice for a language.

    Matching widens deliberately: an exact locale first (es_MX), then any voice
    in the same family (es_ES for "es"), so a caller who asks for a locale
    Piper has never heard of still gets their language rather than English."""
    family = language.split("-")[0].split("_")[0].lower()
    wanted = language.replace("-", "_").lower()

    preferred = {code.lower(): voice for code, voice in PREFERRED_VOICES.items()}

    def quality_rank(entry: dict) -> int:
        quality = entry.get("quality", "")
        return QUALITY_ORDER.index(quality) if quality in QUALITY_ORDER else len(QUALITY_ORDER)

    exact, loose = [], []
    for key, entry in catalogue.items():
        code = (entry.get("language", {}).get("code") or "").lower()
        if code == wanted:
            exact.append((key, entry))
        elif code.split("_")[0] == family:
            loose.append((key, entry))

    def best(bucket: list) -> str | None:
        # The long tail this design exists to serve. Rank by quality, then by
        # name: deterministic, and it does not chase a smaller file that
        # happens to be a worse voice.
        if not bucket:
            return None
        return min(bucket, key=lambda item: (quality_rank(item[1]), item[0]))[0]

    # The locale the caller asked for always outranks their language at large,
    # so es-MX is answered in Mexican Spanish rather than the Castilian
    # reference voice.
    for candidate in (preferred.get(wanted), best(exact), preferred.get(family), best(loose)):
        if candidate and candidate in catalogue:
            return candidate
    return None


def whisper_device() -> tuple[str, str]:
    """Where faster-whisper would run on this machine."""
    try:
        import ctranslate2

        if ctranslate2.get_cuda_device_count() > 0:
            return "cuda", "float16"
    except Exception:  # noqa: BLE001 - no CUDA is the common case, not an error
        pass
    return "cpu", "int8"


def pick_whisper(explicit: str) -> tuple[str, str, str]:
    """Choose the Whisper size this machine can actually keep up with.

    Whisper decodes a fixed thirty-second window however little audio it is
    given, so cost is per call, not per second of speech — and Patter calls
    once a second. Measured on this design: small takes ~2.4 s per chunk on a
    CPU and falls further behind with every word, while on CUDA it takes
    ~0.14 s; base keeps up on a CPU at ~0.9 s. A GPU has the headroom to
    spend on accuracy instead, and large-v3-turbo is where it goes furthest:
    large-v3's encoder with the decoder cut to four layers, so it prices like
    the small end and hears like the large one."""
    device, compute = whisper_device()

    if explicit:
        return explicit, device, compute
    if device == "cuda":
        return "large-v3-turbo", device, compute
    # No GPU: accuracy has to give way to keeping up, because a transcriber
    # that falls behind does not produce a late answer, it produces a growing
    # backlog and a caller talking to nobody. (The languages Parakeet and
    # SenseVoice cover do not land here at all — pick_stt keeps them off
    # Whisper on a CPU.)
    return ("base" if total_ram_gb() >= 2 else "tiny"), device, compute


def pick_stt(explicit_engine: str, explicit_whisper: str, explicit_model: str) -> tuple[str, str, str, str]:
    """Choose the transcription engine and model for this machine and language.

    Returns (engine, model, device, compute); device and compute are
    Whisper's and echo what a fallback would use when the engine is another.
    The ladder: an explicit choice always wins; a GPU runs Whisper
    large-v3-turbo (every language, and the window cost that rules Whisper
    out on a CPU is noise there); a CPU speaking one of Parakeet's languages
    runs Parakeet, whose accuracy a CPU could never buy from Whisper; one
    speaking Chinese, Cantonese, Japanese or Korean runs SenseVoice for the
    same reason; the rest keep the Whisper size the machine can afford."""
    device, compute = whisper_device()

    if explicit_engine == "parakeet":
        model = explicit_model or PARAKEET_MODEL
        return "parakeet", model, device, compute
    if explicit_engine == "sensevoice":
        # There is one export of it, so a stt_model left over from another
        # engine is not a name to go looking for.
        return "sensevoice", SENSEVOICE_MODEL, device, compute
    if explicit_engine == "whisper" or explicit_whisper:
        model, device, compute = pick_whisper(explicit_whisper)
        return "whisper", model, device, compute

    if device == "cpu" and LANGUAGE in PARAKEET_LANGUAGES and total_ram_gb() >= PARAKEET_MIN_RAM_GB:
        return "parakeet", PARAKEET_MODEL, device, compute
    if (device == "cpu" and LANGUAGE in SENSEVOICE_LANGUAGES
            and total_ram_gb() >= SENSEVOICE_MIN_RAM_GB and has_sherpa()):
        return "sensevoice", SENSEVOICE_MODEL, device, compute

    model, device, compute = pick_whisper("")
    return "whisper", model, device, compute


def has_sherpa() -> bool:
    """Whether the runtime SenseVoice needs is in this virtualenv.

    Factor installs it for the languages that want it, but one built before
    SenseVoice was an option may not have it and may not be allowed to fetch
    it. Whisper is there either way."""
    import importlib.util

    return importlib.util.find_spec("sherpa_onnx") is not None


def total_ram_gb() -> float:
    """What this process may use, in GiB: the machine's memory, or the
    container's limit where one is set and smaller.

    The engine ladder is measured against this number, so it has to be the
    memory the server will actually get. A container carved out of a large
    host reports the host's memory through sysconf and is killed at its
    cgroup limit; a Windows machine has no sysconf at all, and assuming a
    comfortable default there picked the gigabyte transducer on boxes that
    could not hold it."""
    total = physical_ram_bytes()
    limit = cgroup_memory_limit()
    if limit and (not total or limit < total):
        total = limit
    if not total:
        return 8.0
    return total / (1024**3)


def physical_ram_bytes() -> int:
    try:
        return os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES")
    except (ValueError, OSError, AttributeError):
        pass
    if sys.platform != "win32":
        return 0
    import ctypes

    class MemoryStatus(ctypes.Structure):
        _fields_ = [
            ("dwLength", ctypes.c_uint32), ("dwMemoryLoad", ctypes.c_uint32),
            ("ullTotalPhys", ctypes.c_uint64), ("ullAvailPhys", ctypes.c_uint64),
            ("ullTotalPageFile", ctypes.c_uint64), ("ullAvailPageFile", ctypes.c_uint64),
            ("ullTotalVirtual", ctypes.c_uint64), ("ullAvailVirtual", ctypes.c_uint64),
            ("ullAvailExtendedVirtual", ctypes.c_uint64),
        ]

    status = MemoryStatus()
    status.dwLength = ctypes.sizeof(MemoryStatus)
    if not ctypes.windll.kernel32.GlobalMemoryStatusEx(ctypes.byref(status)):
        return 0
    return int(status.ullTotalPhys)


def cgroup_memory_limit() -> int:
    """The container's memory ceiling in bytes, 0 where there is none."""
    for path in ("/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"):
        try:
            raw = Path(path).read_text().strip()
        except OSError:
            continue
        if not raw.isdigit():
            continue  # "max": unlimited
        limit = int(raw)
        # cgroup v1 reports "unlimited" as a number near 2**63.
        if 0 < limit < 1 << 60:
            return limit
    return 0


def prepare() -> None:
    """Install everything a local tier needs, then report what was chosen.

    Factor runs this once, at setup, and writes the answer into the config —
    so the first phone call finds the weights already on disk and the choices
    already made."""
    result: dict = {}
    engine, model, device, compute = pick_stt(
        (CFG.get("stt_engine") or "").lower(),
        CFG.get("whisper_model") or "",
        CFG.get("stt_model") or "",
    )
    result["stt_engine"] = engine
    if engine in ("parakeet", "sensevoice"):
        result["stt_model"] = model
        # The Whisper keys stay empty on purpose: writing a fallback nobody
        # downloaded would make the config claim weights the disk does not
        # have.
        result["whisper_model"] = ""
        label, trained = (("Parakeet", PARAKEET_LANGUAGES) if engine == "parakeet"
                          else ("SenseVoice", SENSEVOICE_TRAINED))
        if LANGUAGE not in trained:
            result["warning"] = (
                f"{label} was asked for explicitly, but it is not trained on {LANGUAGE!r} — "
                "expect transcription in the wrong language. Unset stt_engine to let "
                "Factor choose the engine here."
            )
    else:
        result["whisper_model"] = model
        result["whisper_device"] = device
        result["whisper_compute"] = compute
        if CFG.get("need_stt") and device == "cpu":
            # Say it plainly rather than let the user discover it on a call:
            # this machine can run local transcription, but not well. The
            # languages Parakeet and SenseVoice cover rarely land here — this is
            # the long tail Whisper serves alone.
            result["warning"] = (
                f"no GPU here, so transcription runs {model} on the CPU — it keeps up, but it "
                "mishears more than the cloud does, especially outside English. Cloud "
                "speech-to-text with a local voice (tier 3) is the better trade on this machine."
            )

    voice = CFG.get("piper_voice") or ""
    if CFG.get("need_tts"):
        if not voice:
            log("resolving a voice", language=LANGUAGE)
            voice = resolve_voice(CFG.get("language") or "en", fetch_catalogue())
            if not voice:
                die(f"Piper has no voice for {CFG.get('language')!r}; use the cloud tier for speech")
        log("downloading the voice", voice=voice)
        from piper.download_voices import download_voice

        target = DATA_DIR / "piper"
        target.mkdir(parents=True, exist_ok=True)
        download_voice(voice, target)
    result["piper_voice"] = voice

    if CFG.get("need_speaker"):
        target = DATA_DIR / "speaker" / SPEAKER_MODEL_FILE
        if not target.exists():
            log("downloading the speaker model", model=SPEAKER_MODEL_FILE)
            fetch_pinned(SPEAKER_MODEL_URL, target, SPEAKER_MODEL_SHA256, "speaker model")
        segmentation = DATA_DIR / "speaker" / SEGMENT_MODEL_DIR / "model.onnx"
        if not segmentation.exists():
            log("downloading the segmentation model", model=SEGMENT_MODEL_DIR)
            fetch_segmentation(segmentation.parent.parent)
    result["speaker_model"] = SPEAKER_MODEL if CFG.get("need_speaker") else ""

    if CFG.get("need_stt"):
        log("downloading the transcription model", engine=engine, model=model)
        # Constructing the model is what pulls the weights; doing it here
        # means the download happens under the installer's progress, not
        # mid-call.
        if engine == "parakeet":
            load_parakeet(model)
        elif engine == "sensevoice":
            load_sensevoice()
        else:
            from faster_whisper import WhisperModel

            WhisperModel(model, device=device, compute_type=compute,
                         download_root=str(DATA_DIR / "whisper"))

    print(json.dumps(result), flush=True)


def fetch_pinned(url: str, target: Path, digest: str, what: str) -> None:
    """Download url to target, refusing anything but the pinned bytes."""
    import hashlib
    import urllib.request

    target.parent.mkdir(parents=True, exist_ok=True)
    # Download beside the target and move into place, so a fetch cut short
    # never leaves a half-model the server would try to load.
    partial = target.with_suffix(target.suffix + ".part")
    urllib.request.urlretrieve(url, partial)
    with partial.open("rb") as fetched:
        got = hashlib.file_digest(fetched, "sha256").hexdigest()
    if got != digest:
        partial.unlink()
        die(f"the {what} download does not match its pinned checksum (got {got})")
    partial.replace(target)


def fetch_segmentation(into: Path) -> None:
    """Download and unpack the segmentation model beside the embedding one.

    It ships as a tarball rather than a bare .onnx, so the digest is checked
    on the archive and the unpacking is filtered — an archive is a list of
    paths somebody else wrote, and one of them escaping this directory is not
    a failure mode worth leaving open for the sake of two lines."""
    import tarfile
    import tempfile

    into.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=str(into)) as work:
        archive = Path(work) / "segmentation.tar.bz2"
        fetch_pinned(SEGMENT_MODEL_URL, archive, SEGMENT_MODEL_SHA256, "segmentation model")
        with tarfile.open(archive, "r:bz2") as tar:
            tar.extractall(work, filter="data")
        unpacked = Path(work) / SEGMENT_MODEL_DIR
        if not (unpacked / "model.onnx").exists():
            die(f"the segmentation archive has no {SEGMENT_MODEL_DIR}/model.onnx in it")
        shutil.move(str(unpacked), str(into / SEGMENT_MODEL_DIR))


def read_token() -> str:
    """The boot secret Factor shares with its own children, from stdin.

    Not from the environment: an environment is one read of /proc/<pid>/environ
    away for any process of the same user, and a turn once lifted the token
    there to call this server around the voice channel."""
    if sys.stdin is None or sys.stdin.isatty():
        die("no boot token on stdin; the speech server is started by Factor, not by hand")
    token = sys.stdin.readline().strip()
    if not token:
        die("no boot token on stdin; the speech server is started by Factor, not by hand")
    return token


def main() -> None:
    global TOKEN
    if "--prepare" in sys.argv:
        prepare()
        return

    TOKEN = read_token()
    import uvicorn

    uvicorn.run(
        app,
        host=CFG.get("host") or "127.0.0.1",
        port=int(CFG.get("port") or 8726),
        log_level="warning",
    )


if __name__ == "__main__":
    main()
