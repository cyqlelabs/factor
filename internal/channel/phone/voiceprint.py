"""Telling voices apart: who spoke when in a recording, and whose voice it was.

speechserver.py imports this from its own directory. Both answers come from an
ONNX model on onnxruntime, which the speech engines run on already, and the
sound is prepared here in numpy the way each model heard it in training. That
matters more than it looks. sherpa-onnx, which this used to go through, cut the
sound at 7,600 Hz where 3D-Speaker trained up to 8,000, and onnxruntime divided
the end of every clip by the wrong number (see loadable). Between them they cost
the default model 7 callers in every 100 it should have named.
"""

from __future__ import annotations

import functools
import gzip
import mmap
import os
from pathlib import Path

import numpy as np

RATE = 16000
HOP = 160  # samples from one frame of features to the next, 10 ms


def session(model, threads: int):
    import onnxruntime

    options = onnxruntime.SessionOptions()
    options.intra_op_num_threads = threads
    options.log_severity_level = 3
    # Threads that spin while they wait slow down the model that runs next, and
    # the transcription running beside both.
    options.add_session_config_entry("session.intra_op.allow_spinning", "0")
    return onnxruntime.InferenceSession(model, options, providers=["CPUExecutionProvider"])


# ------------------------------------------------------------- whose voice it is


class Voiceprint:
    """Turns one person's speech into a vector: the closer two vectors point,
    the more likely it is one person's voice."""

    def __init__(self, model: str, folder: Path, threads: int) -> None:
        # Factor compares a voice only with profiles made under the same name,
        # and these three hear more than they did when the name was theirs.
        self.name = model if model.startswith("redimnet2-") else model + "/8kHz"
        self._features = FEATURES[model]
        self._session = session(loadable(model, folder), threads)
        self._inputs = [i.name for i in self._session.get_inputs()]
        self.dim = len(self(np.zeros(RATE, np.float32)))

    def __call__(self, speech) -> list[float]:
        heard = self._features(speech)
        feed = {self._inputs[0]: heard}
        if len(self._inputs) > 1:  # TitaNet is told how many frames there are
            feed[self._inputs[1]] = np.array([heard.shape[-1]], np.int64)
        return [float(x) for x in self._session.run(None, feed)[-1][0]]


def loadable(model: str, folder: Path):
    """What onnxruntime can load a model from: its bytes, or a graph on disk
    that finds its weights in the checkpoint beside it."""
    packed = Path(__file__).parent / "redimnet2" / f"{model}.onnx.gz"
    if packed.exists():
        # Two speech servers can share the folder, so it is never half written.
        graph = folder / f"{model}.onnx"
        writing = folder / f"{model}.{os.getpid()}"
        writing.write_bytes(gzip.decompress(packed.read_bytes()))
        writing.replace(graph)
        return str(graph)
    # Up to onnxruntime 1.28 an average over the last, incomplete window of a
    # clip counts the samples that are not there, which halved a part of what
    # CAM++ hears. Without padding, not counting any gives the right answer.
    return (folder / f"{model}.onnx").read_bytes().replace(
        b"\x11count_include_pad\x18\x01", b"\x11count_include_pad\x18\x00")


def frames(sound, length: int):
    return np.lib.stride_tricks.sliding_window_view(sound, length)[::HOP]


def mel(hertz):
    return 1127.0 * np.log(1.0 + hertz / 700.0)


def triangles(bins, corners):
    """Filters that rise and fall between every three corners."""
    low, mid, high = corners[:-2, None], corners[1:-1, None], corners[2:, None]
    return np.maximum(0, np.minimum((bins - low) / (mid - low), (high - bins) / (high - mid)))


@functools.cache
def redimnet2_filters():
    bins = np.linspace(0, RATE // 2, 256)
    filters = triangles(mel(bins), np.linspace(mel(20.0), mel(7600.0), 72 + 2))
    filters[:, 0] = 0
    return filters.T.astype(np.float32), np.hamming(400).astype(np.float32)


def redimnet2_features(speech):
    """ReDimNet2's TFMelBanks."""
    tiny = 1e-8
    filters, window = redimnet2_filters()
    sound = (speech - speech.mean()) / (speech.std() + tiny)
    sound = np.concatenate([sound[:1] - 0.97 * sound[1:2], sound[1:] - 0.97 * sound[:-1]])
    spectrum = np.fft.rfft(frames(np.pad(sound, HOP // 2), 400) * window, 512)[:, :256]
    power = np.clip(spectrum.real ** 2 + spectrum.imag ** 2, tiny, 1 / tiny).astype(np.float32)
    heard = np.log(np.clip(power @ filters, tiny, 1 / tiny) + tiny)
    return (heard - heard.mean(0)).T[None, None].astype(np.float32)


@functools.cache
def kaldi_filters():
    bins = np.arange(256) * RATE / 512
    filters = triangles(mel(bins), np.linspace(mel(20.0), mel(8000.0), 80 + 2))
    window = (0.5 - 0.5 * np.cos(2 * np.pi * np.arange(400) / 399)) ** 0.85
    return filters.T.astype(np.float32), window.astype(np.float32)


def kaldi_features(speech):
    """Kaldi's filter bank with torchaudio's defaults, which 3D-Speaker trains
    on."""
    filters, window = kaldi_filters()
    cut = frames(speech, 400)
    cut = cut - cut.mean(1, keepdims=True)
    cut = np.concatenate([cut[:, :1] * 0.03, cut[:, 1:] - 0.97 * cut[:, :-1]], 1)
    spectrum = np.fft.rfft(cut * window, 512)[:, :256]
    power = (spectrum.real ** 2 + spectrum.imag ** 2).astype(np.float32)
    heard = np.log(np.maximum(power @ filters, np.finfo(np.float32).eps))
    return (heard - heard.mean(0))[None].astype(np.float32)


@functools.cache
def nemo_filters(count: int):
    """Slaney's mel filters: even below 1 kHz, logarithmic above it."""
    def hertz(m):
        return np.where(m < 15, m * 200 / 3, 1000 * np.exp(np.log(6.4) / 27 * (m - 15)))

    corners = hertz(np.linspace(0, 15 + np.log(8) * 27 / np.log(6.4), count + 2))
    filters = triangles(np.arange(257) * RATE / 512, corners) * (2 / (corners[2:] - corners[:-2]))[:, None]
    return filters.T.astype(np.float32), np.pad(np.hanning(400), 56).astype(np.float32)


def nemo_features(speech, count: int):
    """NeMo's log-mel spectrogram, a row per frame."""
    filters, window = nemo_filters(count)
    sound = np.concatenate([speech[:1], speech[1:] - 0.97 * speech[:-1]])
    spectrum = np.fft.rfft(frames(np.pad(sound, 256), 512) * window)
    power = (spectrum.real ** 2 + spectrum.imag ** 2).astype(np.float32)
    return np.log(power @ filters + 2.0 ** -24).astype(np.float32)


def titanet_features(speech):
    heard = nemo_features(speech, 80)
    return ((heard - heard.mean(0)) / (heard.std(0, ddof=1) + 1e-5)).T[None]


FEATURES = {
    "redimnet2-b2": redimnet2_features,
    "redimnet2-b3": redimnet2_features,
    "redimnet2-b6": redimnet2_features,
    "3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced": kaldi_features,
    "3dspeaker_speech_eres2net_sv_en_voxceleb_16k": kaldi_features,
    "nemo_en_titanet_small": titanet_features,
}


# --------------------------------------------------------------- who spoke when


def run_on_older_runtimes(separator: Path) -> None:
    """Rewrite the one signed convolution in the 8-bit model as an unsigned one.

    onnxruntime before 1.24 has no signed kind, and 1.23 is the last there is
    for a Mac on Intel. The weights and their zero point both move by 127, so
    what it computes stays the same."""
    zero = b"\x10\x03*\x01\x00B&model.upsampler.conv.weight_zero_point"
    weights = b"\x10\x03B%model.upsampler.conv.weight_quantizedJ\x80\x806"
    with separator.open("r+b") as file, mmap.mmap(file.fileno(), 0) as model:
        at = model.find(zero)
        model[at:at + 5] = b"\x10\x02*\x01\x7f"
        at = model.find(weights)
        model[at + 1] = 2
        at += len(weights)
        signed = np.frombuffer(model[at:at + 884736], np.int8)
        model[at:at + 884736] = (signed.astype(np.int16) + 127).astype(np.uint8).tobytes()


class Separator:
    """NVIDIA's Nemotron-3-Diarization: for every 10 ms, which of up to eight
    people is talking. It numbers them by who spoke first."""

    # A person's stretches closer than this are one, across a breath, and
    # anything shorter is a click rather than somebody.
    JOIN_S = 0.5
    SHORTEST_S = 0.2

    def __init__(self, model: Path, threads: int) -> None:
        self._session = session(str(model), threads)

    def __call__(self, waveform) -> list[tuple[float, float, int]]:
        """Who spoke when, as (start, end, person) in seconds."""
        heard = nemo_features(waveform, 128)[None]
        steps = -(-heard.shape[1] // 8)
        talking = self._session.run(None, {
            "input_features": heard,
            "cached_embeds": np.zeros((1, 0, 512), np.float32),
            "attention_mask": np.ones((1, steps), np.int64),
        })[0][0] > 0
        return sorted(
            (start, end, person) for person in range(talking.shape[1])
            for start, end in self.stretches(talking[:, person]))

    def stretches(self, talking) -> list[tuple[float, float]]:
        turns = np.flatnonzero(np.diff(np.concatenate([[0], talking.astype(np.int8), [0]]))) * HOP / RATE
        out: list[list[float]] = []
        for start, end in turns.reshape(-1, 2).tolist():
            if out and start - out[-1][1] < self.JOIN_S:
                out[-1][1] = end
            else:
                out.append([start, end])
        return [(start, end) for start, end in out if end - start >= self.SHORTEST_S]
