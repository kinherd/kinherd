# Changelog

Changes on `main` that are not released yet. What has shipped is on https://kinherd.dev/changelog/.

## Unreleased

**Try your own devices in the browser**

- New page `/account/try`, "Try it" in the account menu: send a picture or a message to a model on your own devices from the browser, without a key and without credits.
- Your own devices name a picture, compare two pictures or answer a question, for 0 credits.
- A question gets a short, whole answer also from a model that can think first: the page switches that off, asks for plain text in at most 200 words and allows 500 tokens.
- Bold text, headings, lists and code in an answer are shown as such, not with their Markdown signs. Nothing in an answer becomes a link or a picture.
- Two pictures: the page gives the number and explains how to read it.
- Models that give raw scores show the names in order, without wrong percentages.
- The page shows which of your devices are connected but waiting, with their models, and why: "Waiting until nobody uses this computer for 10 minutes", "Waiting until its screen is off for 5 minutes".
- A device that is too old for this page says "needs an update" and names the model.
- A computer that is connected while its model server is down says "no model ready", and where to look for the reason.
- Each answer names the device. Its sealing key is under "How this is protected", so you can compare it with the key the device shows.
- If a device you know comes with a different or invalid key, the page sends nothing. You can accept a changed key after comparing it.
- If a device stops serving while the page is open, or pauses while you ask, the page says so in plain words.
- Choosing another device or model clears the old answer.
- Screen readers say when a picture was chosen.

**A computer that is in use**

- A computer that waits because somebody uses it, it runs on battery or it is too warm still shows its models on the pages Credits, Overview and "Try it". Before, it looked like a computer without a model. This needs the new version of the node on the computer.
- You can switch a model on for others and set its price while the computer waits. Others get it only while the computer is free.
- A chat model on a computer has no switch and no price on Credits any more, because others never get it. The page says so: "Only you can use this model."
- A connected device without a running model says "No model is ready on this device" on Credits, in the words of the other pages.
- The three pages say what a device waits for in the same words, and `kinherd-node status` on the computer uses them too.
- While the only chat model of a computer still loads, `kinherd-node status` says `STARTING`. It said `SERVING`.
- No request goes to a computer that waits, and it does not count as an offer on the market.

**The market**

- New public page `/public/market`: which models other people's devices offer now, what each does, how many devices offer it, and the lowest and suggested price for a small, medium and large request.
- The page explains that credits are never money, that owners set prices, that your own devices cost nothing, what share the hub keeps, and how to use or offer a device.
- The benchmark registry links to the market page when the hub has credits switched on. Hosts that show only the website have the page too.
- A chat model on a node that cannot answer sealed chats is no longer shown as on offer.

**The overview of your account**

- On a hosted hub with credits, the overview shows two ways: use your own devices for free, or use the market for credits. A device that is ready links to "Try it", and an offer to the market page.
- It says what to do next with your own devices: add one, connect it, give it a model, or why it is not serving now, also when a paused device lists no model.
- It says when a computer runs a version of the node that cannot answer chats on this hub and needs an update.
- It names the models that other people offer now and the lowest price of a small request, or says that nobody else offers one.
- The first steps also end for somebody without a device, once a first request ran on the market.
- The list of keys says how often the page "Try it" was used and that each question or picture counts as two requests.

**Chat models on a phone**

- Other people can use a chat model on your phone too, when its package is signed by a key the phone trusts, your hub has that package, and you share the phone or put the model on the market. Without a signed package the model stays yours only.
- The phone takes such a request only sealed, so the hub passes on the question and the answer without reading them. The phone stores and logs neither. Such a request comes from the sealing API or the proxy. One through the OpenAI or Anthropic API of the hub fails when the hub picks the phone.
- An answer for somebody else has at most 400 tokens. Your own answers are as long as before.
- Your own chat goes first: it waits for one answer for somebody else at most.
- The card "Chat models" in the app says who can use each model: "Only you" without a signed package, else what you chose on the hub. If your hub does not have the package, the model is yours only; the card says so if the hub reports it.

**kinherd-node on a Mac**

- The release holds `kinherd-node` for the Mac, with Apple silicon and with an Intel processor. You no longer have to build it.
- One line installs it: the same `install.sh` as on Linux, from your hub or from GitHub.
- It checks the publisher's signature with what macOS brings, from macOS 14 on, without Homebrew and without developer tools. A Mac that cannot check it installs nothing.
- A Mac still does not update itself. `kinherd-node status`, `kinherd-node update` and the page *Devices* now say when a newer version is there and show the line that installs it.
- Running the line again keeps the pairing, the settings and the service. If you start the node by hand, it adds no service and says how to start the node again. It refuses a version older than the one you have.

**Keys, `kinherd proxy` and the Python client**

- A key that can use no model now gets the reason: in `hint` of `GET /v1/models`, and in the error for a model.
- `kinherd proxy` refuses a model of the wrong kind before it sends your request, so it costs no credits: chats need a chat model, texts a text-embedding model, images an image-embedding model.
- An embeddings request that mixes texts and images is refused at once, with the number of the input that does not fit.
- Another device that offers the same model for something else no longer stops requests to the device you pinned.
- When a page of a reverse proxy answers instead of the hub, the app gets a short error with the status, and `Retry-After` is passed on.
- `kinherd proxy`, its docs and the Python README say what you can check on your own device, on a group's and on a stranger's, and what a pin does not protect against.
- The docs and the Python error say what you see when a pinned device was installed again: a stranger's device comes back under a new name as an unknown device.

**The Linux and macOS node**

- When a model server that you run yourself (`url`) is stopped while it answers, the request ends within about 30 seconds and says that the model is not available. It waited for the hub's limit of 5 minutes before.
