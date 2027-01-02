# Changelog

Changes on `main` that are not released yet. What has shipped is on https://kinherd.dev/changelog/.

## Unreleased

**Try your own devices in the browser**

- New page `/account/try`, "Try it" in the account menu: send a picture or a message to a model on your own devices from the browser, without a key and without credits.
- Your own devices name a picture, compare two pictures or answer a question, for 0 credits.
- A question or a picture can also go to somebody else's device, for credits, also when you have no device of your own. Switch on "Ask other people's devices too": the page shows the models that others offer and your own devices do not have now, and what they cost. The switch is off each time you open the page.
- You see the price of your message or picture before it is sent, and nothing is sent until you agree. Credits are taken only when an answer comes back. To compare two pictures you agree once, to the price of both; if the second one gets no answer, the page says what the first one cost. If the page cannot open or show an answer that was paid, it says what it cost.
- A photo for somebody else's device is made smaller, at most 768 pixels wide and high, when it then costs the small price. The page says so beside the price. A device of your own, or one that is free for you, gets it with up to 1024 pixels.
- In the overview, "Use the market" leads to this page while others offer a model. You need no key for it.
- A device that somebody shares with you in a group is free on this page, also when it is on the market. It shows once the switch is on.
- The owner of the device can see the picture or read the question. The place and the time that a photo holds stay in your browser. An answer to a question has at most 400 tokens.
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
- After an update of the hub, the page never runs with an older script that a cache in front of the hub kept.

**A computer that is in use**

- A computer that waits because somebody uses it, it runs on battery or it is too warm still shows its models on the pages Credits, Overview and "Try it". Before, it looked like a computer without a model. This needs the new version of the node on the computer.
- You can switch a model on for others and set its price while the computer waits. Others get it only while the computer is free.
- A chat model from the `config.json` of a computer has no switch and no price on Credits any more, because others never get it. The page says so: "Only you can use this model."
- `PUT /v1/listings` refuses to put such a chat model on the market, with the same sentence. It took the request before, without effect.
- A model that is on the market and no longer has a suggested price can be paused and resumed with `"enabled"` in `PUT /v1/listings`. The hub refused both.
- `PUT /v1/listings` answers `404` for a device of another account, as for one that does not exist. It was `403`.
- Credits says when a model is paused in `PUT /v1/listings`. It called such a model private, although nobody could use it. Sharing the model there ends the pause.
- An older node that waits lists no models. Credits no longer says that it "has not reported any models yet", only what it waits for.
- A connected device without a running model says "No model is ready on this device" on Credits, in the words of the other pages.
- The page Devices says what a device waits for, too. It showed such a device only as online.
- The four pages say what a device waits for in the same words, and `kinherd-node status` on the computer uses them too.
- While the only chat model of a computer still loads, `kinherd-node status` says `STARTING`. It said `SERVING`.
- No request goes to a computer that waits, and it does not count as an offer on the market.

**The market**

- New public page `/public/market`: which models other people's devices offer now, what each does, how many devices offer it, and the lowest and suggested price for a small, medium and large request.
- The page explains that credits are never money, that owners set prices, that your own devices cost nothing, what the fee is, and how to use or offer a device.
- The benchmark registry links to the market page when the hub has credits switched on. Hosts that show only the website have the page too.
- A chat model on a node that cannot answer sealed chats is no longer shown as on offer.
- After 5 requests in 10 minutes that reached a stranger's device and cost nothing, because of the one who sent them, the device is not offered to that account until the first of them is 10 minutes old. The answer says why and when to try again. Your own devices and your groups are not affected.
- When every device that you could use for a model is only busy with other requests, `GET /v1/sealing/keys` says so with `429 busy` and when to try again. It was an empty list.
- A device that takes requests and does not answer them, 3 times in 10 minutes, is not offered to that account for the rest of this time, and to nobody when two accounts saw it and it served no other account in these 10 minutes. It comes back by itself. A chat that waited for minutes without an answer counts for longer, so three in a row are enough. A request that only waited behind your own earlier ones does not count.
- Models on a stranger's device are offered for credits only when they are the hub's own signed packages. A folder that nobody signed on a Linux or Mac node, every model of a node older than 0.3.2, and another package under the same name are no longer offered; you and your groups keep using it. The Android app 0.3.7 stays on offer. An operator can ask every device to name its package with `market.requirePackageDigest`.
- The page Credits says why one of your models is not offered to others, and so does `notOffered` in `GET /v1/listings`.
- Credits page: you can report a use between you and another account for 90 days, with a reason from a short list. An operator looks at it. A report only informs: it gives no credits back, and the other person does not see it.
- Programs report a request with `POST /v1/credits/reports` or `kinherd.report()` in Python, with the key that made it.
- Credits page: one button, "Stop offering all my devices", ends what strangers can use for credits on all your devices, also on one that is away or resting and for a model that is paused. A running request still ends and is paid, and your prices are kept. What you share in groups stays shared. The button is there as long as an offer stands, also when a paused model is the only one. Programs use `POST /v1/credits/stop`.
- Beside the switches, the page says that people on the same network cannot use a device for credits, when earnings can be spent, and what is taken out of each payment.
- A browser asks for the market page and `GET /public/v1/market` each time instead of keeping them for 5 minutes, so an offer that ended is gone at the next look.
- Credits says in the history which uses cost nothing and have no line there, for example a request that was refused or got no answer. There is nothing to report for them.
- Beside the switch of a chat model, Credits says that the price is for one message and one answer of at most 400 tokens, that your device then writes text for people you do not know, and that neither of you sees who the other is. The list of prices and the market page name the same length.
- Credits has the earnings of today above those of the last 30 days, and explains the fee only once, beside the switches.
- Operators get reports as the event `credits.reported` and at `GET /v1/admin/credits/reports`.

**The overview of your account**

- On a hosted hub with credits, the overview shows two ways: use your own devices for free, or use the market for credits. A device that is ready links to "Try it", and an offer to the market page.
- It says what to do next with your own devices: add one, connect it, give it a model, or why it is not serving now, also when a paused device lists no model.
- It says when a computer runs a version of the node that cannot answer chats on this hub and needs an update.
- It names the models that other people offer now and the lowest price of a small request, or says that nobody else offers one.
- The first steps also end for somebody without a device, once a first request ran on the market.
- The list of keys says how often the page "Try it" was used and that each question or picture counts as two requests.

**Chat models on a phone**

- Other people can use a chat model on your phone too, when its package is signed by a key the phone trusts, your hub has that package, and you share the phone or put the model on the market. Without a signed package the model stays yours only.
- The phone takes such a request only sealed, so the hub passes on the question and the answer without reading them. The phone stores and logs neither. Such a request comes from the sealing API or the proxy. One through the OpenAI or Anthropic API of the hub goes to another device with the model, and fails when there is none.
- An answer for somebody else has at most 400 tokens. Your own answers are as long as before.
- Your own chat goes first: it waits for one answer for somebody else at most.
- The card "Chat models" in the app says who can use each model: "Only you" without a signed package, else what you chose on the hub. If your hub does not have the package, the model is yours only, and the card says so.
- `GET /v1/listings` says with `ownerOnly` which chat models nobody but you can use.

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
- When no device takes a sealed request now, the Python client says `busy` or `rate_limited`, with `Retry-After` in the error's `headers`. It said `job_key_unknown`.
- When a page of a reverse proxy answers instead of the hub, the app gets a short error with the status, and `Retry-After` is passed on.
- `kinherd proxy`, its docs and the Python README say what you can check on your own device, on a group's and on a stranger's, and what a pin does not protect against.
- The docs and the Python error say what you see when a pinned device was installed again: a stranger's device comes back under a new name as an unknown device.

**The Linux and macOS node**

- Where `install.sh`, `kinherd-node up`, `install` and `pair` tell you how to start the node yourself, they name `kinherd-node run --always`, as the quickstart does, and say that the node then also answers on battery and while the computer is in use.
- A computer runs signed chat packages with the llama-server installed on it, and can share such a model for credits while llama-server runs in a sandbox. An answer for somebody else has at most 400 tokens. You can switch it on for others also while the computer waits. A chat model from `config.json` stays yours only.
- A recipe installs a signed chat package on a computer, loads the model and reports how many tokens per second it writes, or why it failed. Chat recipes failed before.
- Before a download the node checks that the disk has room for the model and 1 GiB more. If not, it says how much is needed and how much is free, and tries again later.
- `kinherd-node status` names the package of a chat model, its version and who signed it, and says whether others may use it, or why not.
- When a model server that you run yourself (`url`) is stopped while it answers, the request ends within about 30 seconds and says that the model is not available. It waited for the hub's limit of 5 minutes before.
