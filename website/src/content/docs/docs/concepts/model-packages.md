---
title: "Model packages"
description: "How a model is packaged, verified and matched to an accelerator."
sidebar:
  order: 5
---

A model package is a directory: `manifest.json`, the model file (`.tflite` for images, `.gguf` for
chat) and, for classifiers, `labels.txt`.

- The **manifest** declares the task (`image-embedding`, `image-classification` or `chat`), the input (size, preprocessing,
  layout, dtype, normalisation), the output, an ordered list of accelerators, the memory it needs and its licence.
- The gateway **verifies the SHA-256** of the model file before serving it, and caches the check so a 600 MB model is
  hashed once. Unknown manifest fields are rejected, so a typo fails loudly.
- **Accelerator selection** walks the list in order: a package with `["gpu", "npu", "cpu"]` runs on the phone's GPU
  and the TV's NPU.
- **Signatures** (Ed25519 over the manifest) say who made a package. A hub refuses to store one that is not signed with a
  [publisher key](/docs/getting-started/image-models/#1-make-a-publisher-key) it trusts. A Linux node runs only signed
  packages from keys it trusts. An Android device refuses a package signed with a key it does not trust; it accepts an
  unsigned one only when you copy it onto the device yourself, and with `"requireSignature": true` not even then.

A chat model on a Linux computer or a Mac needs no package: `kinherd-node up` adds the `.gguf` file you put there.

The full schema: [Model package format](/docs/reference/model-package/).

```sh
kinherd sign -hash -key ~/.aigw/publisher.key my-model/manifest.json   # fills in the checksums and signs
kinherd package push my-model                                          # checks it and stores it on the hub
```

Step by step: [Run image models](/docs/getting-started/image-models/).
