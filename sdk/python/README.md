# aigateway (Python)

A few lines on top of the official [`openai`](https://pypi.org/project/openai/) package for calling an AI gateway
hub: the base URL (`<hub>/openai/v1`), the key from the environment, inline images as data URLs, and the gateway's
`X-AIGW-Path` headers (was the request served on your LAN or through the cloud). Everything else is the normal
OpenAI client.

```sh
pip install ./sdk/python          # from a checkout of this repository
export AIGW_HUB=http://192.168.1.10:8080 AIGW_KEY=sk-aigw-…
```

```python
import aigateway

client = aigateway.client()   # openai.OpenAI(base_url=$AIGW_HUB/openai/v1, api_key=$AIGW_KEY); kwargs pass through

# chat, with the path the hub took
reply, path = aigateway.chat(client, "qwen2.5-1.5b-instruct", "Say hello in Portuguese", max_tokens=50)
print(reply.choices[0].message.content, reply.usage.total_tokens)
print(path.path, path.detail)          # "local hub-lan", or "cloud hub-public" through Cloudflare

# streaming is plain openai
for chunk in client.chat.completions.create(model="qwen2.5-1.5b-instruct", stream=True,
                                            messages=[{"role": "user", "content": "A haiku about routers"}]):
    if chunk.choices:
        print(chunk.choices[0].delta.content or "", end="", flush=True)

# images go inline (the hub never fetches URLs); the model needs vision (an mmproj, docs/LLM.md)
reply, _ = aigateway.chat(client, "qwen2.5-vl-3b", [{"role": "user", "content": [
    {"type": "text", "text": "What is in this photo?"},
    aigateway.image_part("photo.jpg")]}])

# the Responses API works too (stateless: no previous_response_id, pass the history in input)
r = client.responses.create(model="qwen2.5-1.5b-instruct", input="Say hello in Portuguese")
print(r.output_text)

# embeddings, also plain openai
vec = client.embeddings.create(model="clip-l14-336", input=[aigateway.image_part("photo.jpg")["image_url"]["url"]]).data[0].embedding

# the path of any call: use with_raw_response
raw = client.embeddings.with_raw_response.create(model="stub-text", input="hello")
print(aigateway.path_of(raw).local)

# a local-only key refused off the LAN says what was missing (raised after one try: the hub sends
# X-Should-Retry: false, which the openai package obeys)
import openai
try:
    client.chat.completions.create(model="qwen2.5-1.5b-instruct", messages=[{"role": "user", "content": "hi"}])
except openai.APIStatusError as e:
    print(e.status_code, aigateway.path_of(e).missing)    # 409 ('client-lan',)
```

`aigateway.async_client()` returns an `openai.AsyncOpenAI` the same way.

## Tests

Offline (the client talks to a mock transport):

```sh
pip install openai pytest && python -m pytest sdk/python/tests
```

The hub also speaks the Anthropic Messages API on `$AIGW_HUB/anthropic` (the Anthropic SDKs and other Messages API clients with
`ANTHROPIC_BASE_URL`; [docs/LLM.md](../../docs/LLM.md#anthropic-messages-and-the-openai-responses-api)); this wrapper is for the OpenAI SDK only.
