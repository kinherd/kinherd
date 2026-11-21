# Live demo model

`mobilenetv2-12-int8.onnx` is downloaded at build time by `scripts/fetch-model.mjs` (pinned URL + SHA-256 in
`src/data/sandbox-model.json`) and is not committed.

- Model: MobileNetV2 1.0, int8 quantised, ONNX opset 12, 3.5 MB, 68.30 % ImageNet top-1 (published).
- Source: ONNX Model Zoo, <https://github.com/onnx/models/tree/main/validated/vision/classification/mobilenet>.
- Licence: Apache-2.0 (the ONNX Model Zoo repository licence).
- Labels: the 1000 ImageNet-1k class names from the same repository's `synset.txt` (`src/data/imagenet-labels.json`).
- Runtime: ONNX Runtime Web 1.31.1 (MIT), WebAssembly backend, self-hosted under `/ort/`.
