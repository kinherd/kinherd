---
title: "Run image models"
description: "Sign your own model packages with a publisher key, push them to your hub and let your devices install them."
sidebar:
  order: 6
---

A chat model on a Linux computer or a Mac is a file you put there yourself ([Quickstart](/docs/getting-started/quickstart/)).
Image models work differently, and so do all models on phones and TVs: the hub hands them out as **signed packages**.
A device installs a package only if it is signed with a **publisher key** that the device trusts, so you make a key of
your own first.

- A **package** is the model file with a description of it (`manifest.json`).
- A **recipe** says which devices install which package.

There is no ready-made package to download yet. You need a model of your own in the `.tflite` format, a hub that runs, and
[Go](https://go.dev/dl/) 1.27.1 or newer.

## 1. Make a publisher key

In the `kinherd` folder you cloned:

```sh
cd server
go build -o ~/.local/bin/kinherd ./cmd/kinherd      # the admin command
export PATH="$HOME/.local/bin:$PATH"
kinherd keygen -out ~/.aigw -name publisher
```

`keygen` prints the **key id**, 16 letters and digits. Note it: you name it when you pair a device. The file
`~/.aigw/publisher.key` is the secret half. Whoever has it can sign models for your devices, so keep it out of git
and shared folders.

Tell the hub to accept packages signed with it, and restart the hub:

```sh
sed -i.bak "s|^AIGW_PUBLISHER_KEYS=.*|AIGW_PUBLISHER_KEYS=$(cat ~/.aigw/publisher.pub)|" .env
docker compose up -d
export AIGW_HUB=http://localhost:8080 AIGW_ADMIN_KEY=$(grep ^AIGW_ADMIN_KEY .env | cut -d= -f2)
```

## 2. Make the package

Put three files in a folder, here `my-classifier/`: `model.tflite`, `labels.txt` (one label per line) and
`manifest.json`:

```json
{
  "schema": 1,
  "id": "my-classifier",
  "version": "1",
  "task": "image-classification",
  "runtime": "litert",
  "file": "model.tflite",
  "sha256": "",
  "input": {"kind": "image", "size": 224, "preprocess": "center-crop", "layout": "NHWC", "dtype": "uint8"},
  "output": {"kind": "labels", "labels": "labels.txt", "topK": 5},
  "accelerators": ["npu", "cpu"],
  "memoryMB": 40
}
```

`size`, `preprocess`, `layout` and `dtype` must match how your model was trained. Every field is described in
[Model package format](/docs/reference/model-package/). Then sign the package (`-hash` fills in the checksums of the
files) and push it to the hub:

```sh
kinherd sign -hash -key ~/.aigw/publisher.key my-classifier/manifest.json
kinherd package push my-classifier
```

## 3. Say which devices run it

A recipe for Linux computers, `recipe-source.yaml`:

```yaml
schema: 1
id: my-classifier-linux
version: 1
title: My classifier on Linux computers
match:
  os: {linux: ">=5"}
node:
  adapter: linux
models:
  - id: my-classifier
    version: "1"
```

```sh
kinherd sign -key ~/.aigw/publisher.key -o recipe.yaml recipe-source.yaml
kinherd recipe push recipe.yaml
```

Recipes for phones and TVs, with all fields: [Recipes](/docs/reference/recipes/).

## 4. Let the device trust your key

- **An Android phone or TV** gets the hub's publisher keys when you
  [pair it](/docs/getting-started/nodes/#android-phones-and-tvs). Paired with the QR code, it trusts them at once; otherwise it shows
  each key and asks: compare the key id with yours and choose *Trust*. If it was paired before you made the key,
  choose *Reset pairing* in the app's settings first; only then can it pair again.
- **A Linux computer** needs the TensorFlow Lite library besides the node program. The installer of your own hub
  brings both: see [From your own hub](/docs/getting-started/nodes/#from-your-own-hub).
- **A computer that is already paired:** `kinherd-node pair <hub address> --again --publisher <your key id>`, with the hub
  address you used before. From version 0.3.8 a running node starts itself again with the new keys. An older one needs
  `kinherd-node install --restart`, or Ctrl-C and a new start with the options it had, such as
  `kinherd-node run --always`. The hub lists the computer under a new name, such as `MacBook-Pro-2`, and removes the old
  entry. If the command says that the hub did not confirm this, or the old entry is still listed, remove it there yourself.
- **A Mac** runs chat models only: there is no ready TensorFlow Lite library for it.

The dashboard's *Models* page shows the model once a device has installed it. If it does not appear,
`kinherd-node status` on the computer, or the status screen of the app, says why.

## 5. Send a picture

```sh
export AIGW_KEY=sk-aigw-...       # a client key: dashboard, Keys, Create
curl -s -H "Authorization: Bearer $AIGW_KEY" --data-binary @photo.jpg \
  http://localhost:8080/v1/models/my-classifier/run
```

The answer holds the labels, the device that ran the model (`servedBy`) and how long each stage took
([Native API](/docs/api/native/)).
