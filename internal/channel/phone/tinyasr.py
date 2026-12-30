"""TinyASR, Telegram's speech recognizer, called from Python through its C API.

speechserver.py imports this from its own directory. The library is Factor's
build of it (tinyasr/build.sh, which also says what the patch beside it is for).
"""

from __future__ import annotations

import ctypes
import json

ERROR_BYTES = 512


class TinyASR:
    """One language, one recording at a time. It has a speech detector of its
    own, and answers a recording nobody spoke in with no text."""

    def __init__(self, library: str, weights: str, vad: str, language: str, threads: int) -> None:
        self._lib = lib = ctypes.CDLL(library)
        handle, text, size = ctypes.c_void_p, ctypes.c_char_p, ctypes.c_size_t
        for name, answers, takes in (
            ("load_file", handle, [text, text, text, size]),
            ("free", None, [handle]),
            ("set_threads", None, [handle, ctypes.c_uint32]),
            ("file_new", handle, [handle, text, ctypes.c_uint32, text, size]),
            ("file_push", None, [handle, ctypes.POINTER(ctypes.c_float), size]),
            ("file_finish", None, [handle]),
            ("file_next", text, [handle]),
            ("file_free", None, [handle]),
        ):
            call = getattr(lib, "tinyasr_" + name)
            call.restype, call.argtypes = answers, takes
        self._language = language.encode()
        why = ctypes.create_string_buffer(ERROR_BYTES)
        self._model = lib.tinyasr_load_file(weights.encode(), vad.encode(), why, ERROR_BYTES)
        if not self._model:
            raise RuntimeError(f"could not load {weights}: {why.value.decode()}")
        lib.tinyasr_set_threads(self._model, threads)

    def read(self, waveform) -> str:
        """What was said in 16 kHz mono float samples."""
        lib, why = self._lib, ctypes.create_string_buffer(ERROR_BYTES)
        recording = lib.tinyasr_file_new(self._model, self._language, 0, why, ERROR_BYTES)
        if not recording:
            raise RuntimeError(why.value.decode())
        try:
            samples = waveform.ctypes.data_as(ctypes.POINTER(ctypes.c_float))
            lib.tinyasr_file_push(recording, samples, len(waveform))
            lib.tinyasr_file_finish(recording)
            said = ""
            while (piece := lib.tinyasr_file_next(recording)) is not None:
                for word in json.loads(piece):
                    said += ("" if word.get("join") else " ") + word["text"]
            return said.strip()
        finally:
            lib.tinyasr_file_free(recording)

    def __del__(self) -> None:
        if getattr(self, "_model", None):
            self._lib.tinyasr_free(self._model)
