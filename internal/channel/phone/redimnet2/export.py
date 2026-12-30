#!/usr/bin/env python3
"""Writes redimnet2-*.onnx.gz, the graphs speechserver.py tells voices apart with.

ReDimNet2 (MIT) is published as PyTorch checkpoints, and PyTorch is 900 MB no
speech server needs. A graph here holds the network and none of its weights:
each one says where in the published checkpoint its numbers are, since a
checkpoint is a zip file that stores them uncompressed. So the server downloads
the checkpoint from the people who trained it and onnxruntime reads it as is.

    pip install torch onnx onnxscript onnxruntime
    git clone https://github.com/PalabraAI/redimnet2
    export.py redimnet2/ checkpoints/

checkpoints/ needs the files named in MODELS, from the v1.0.0 release. The sound
comes in as speechserver.py's redimnet2_features writes it, so the two have to
agree, and the output says whether they do."""
import gzip
import importlib.util
import io
import pickle
import sys
import zipfile
from pathlib import Path

import numpy as np
import onnx
import onnxruntime
import torch

MODELS = {
    "redimnet2-b2": "b2-vox2-lm.pt",
    "redimnet2-b3": "b3-vb2+vox2+cnc2_v0-lm.pt",
    "redimnet2-b6": "b6-vb2+vox2_v0-lm.pt",
}
HERE = Path(__file__).resolve().parent


class Network(torch.nn.Module):
    """ReDimNet2 after its own front end."""

    def __init__(self, model):
        super().__init__()
        self.model = model
        model.spec = torch.nn.Identity()

    def forward(self, features):
        return self.model(features)


def places(checkpoint: Path) -> dict[str, tuple[int, int]]:
    """Where each tensor's bytes are in the file: name to (offset, length)."""

    class Reader(pickle.Unpickler):
        def persistent_load(self, saved):
            return saved[2]  # the name of the entry that holds the storage

        def find_class(self, module, name):
            if name == "OrderedDict":
                return dict
            if name == "_rebuild_tensor_v2":
                return lambda entry, start, size, stride, *_: (entry, start, size, stride)
            if name in ("FloatStorage", "LongStorage"):
                return name
            raise pickle.UnpicklingError(f"{module}.{name} in a checkpoint")

    out = {}
    with zipfile.ZipFile(checkpoint) as packed, checkpoint.open("rb") as raw:
        entries = {i.filename: i for i in packed.infolist()}
        pickled = next(n for n in entries if n.endswith("/data.pkl"))
        root = pickled.removesuffix("data.pkl")
        tensors = Reader(io.BytesIO(packed.read(pickled))).load()["state_dict"]
        for name, (entry, start, size, stride) in tensors.items():
            info = entries[f"{root}data/{entry}"]
            assert info.compress_type == zipfile.ZIP_STORED
            contiguous = tuple(int(np.prod(size[i + 1:])) for i in range(len(size)))
            if any(a != b for a, b, n in zip(stride, contiguous, size) if n > 1):
                continue
            raw.seek(info.header_offset + 26)
            named, extra = np.frombuffer(raw.read(4), "<u2")
            offset = info.header_offset + 30 + int(named) + int(extra) + 4 * start
            out[name] = (offset, 4 * int(np.prod(size)))
    return out


def export(name: str, checkpoint: Path, features, waveform) -> None:
    from redimnet2 import ReDimNet2Wrap

    saved = torch.load(checkpoint, map_location="cpu", weights_only=True)
    model = ReDimNet2Wrap(**saved["model_config"])
    model.load_state_dict(saved["state_dict"])
    model.eval()
    heard = features(waveform)
    with torch.no_grad():
        want = model(torch.from_numpy(waveform)[None]).numpy()[0]
        theirs = model.spec(torch.from_numpy(waveform)[None]).numpy()
    print(name, "features differ by at most", np.abs(theirs - heard[0]).max())

    # Neither folded nor fused, so that every weight is still the checkpoint's
    # own. onnxruntime does both as it loads.
    whole = io.BytesIO()
    torch.onnx.export(
        Network(model).eval(), (torch.from_numpy(heard),), whole, dynamo=False,
        input_names=["features"], output_names=["embedding"], dynamic_axes={"features": {3: "frames"}},
        opset_version=17, do_constant_folding=False, training=torch.onnx.TrainingMode.PRESERVE)
    graph = onnx.load_from_string(whole.getvalue())
    held = places(checkpoint)
    for weight in graph.graph.initializer:
        offset, length = held[weight.name.removeprefix("model.")]
        assert length == len(weight.raw_data)
        weight.ClearField("raw_data")
        weight.data_location = onnx.TensorProto.EXTERNAL
        for key, value in (("location", f"{name}.pt"), ("offset", offset), ("length", length)):
            weight.external_data.add(key=key, value=str(value))
    for node in graph.graph.node:
        node.ClearField("doc_string")
        node.ClearField("name")
    onnx.save_model(graph, HERE / f"{name}.onnx")  # beside a link to its weights, to try it
    link = HERE / f"{name}.pt"
    link.unlink(missing_ok=True)
    link.hardlink_to(checkpoint)
    try:
        session = onnxruntime.InferenceSession(str(HERE / f"{name}.onnx"), providers=["CPUExecutionProvider"])
        got = session.run(None, {"features": heard})[0][0]
    finally:
        link.unlink()
    print(name, "agrees with PyTorch to", float(got @ want / np.linalg.norm(got) / np.linalg.norm(want)))
    packed = HERE / f"{name}.onnx.gz"
    packed.write_bytes(gzip.compress((HERE / f"{name}.onnx").read_bytes(), 9, mtime=0))
    (HERE / f"{name}.onnx").unlink()
    print(name, packed.stat().st_size, "bytes")


def main() -> None:
    source, checkpoints = map(Path, sys.argv[1:])
    sys.path.insert(0, str(source))
    spec = importlib.util.spec_from_file_location("voiceprint", HERE.parent / "voiceprint.py")
    voiceprint = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(voiceprint)
    noise = np.random.default_rng(0).standard_normal(48000) * 0.1 * np.sin(np.arange(48000) / 900)
    for name, file in MODELS.items():
        export(name, checkpoints / file, voiceprint.redimnet2_features, noise.astype(np.float32))


if __name__ == "__main__":
    main()
