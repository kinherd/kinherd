# Home Assistant and Frigate: setting up the MQTT bridge

A short how-to for one example integration of the gateway: the MQTT bridge with Home Assistant (and optionally
Frigate). The design, all topics and every option are in [MQTT-BRIDGE.md](MQTT-BRIDGE.md). Tested end to end in
Nov 2026 ([screenshots](assets/ha-test/)).

What you get: a Frigate event (a bird at the feeder, a car in the driveway) or any MQTT message with an image runs
a model on **your own** gateway nodes. The result shows up in Home Assistant as a sensor (top label, with the scores
as attributes) and an event entity you can automate on.

## 1. Prerequisites

- **Home Assistant** with the **MQTT** integration and a broker, normally the **Mosquitto broker** add-on
  (Settings → Add-ons → Mosquitto broker → Install, Start; then Settings → Devices & services → MQTT → Configure).
  The bridge speaks MQTT v5, which Mosquitto supports.
- **A broker user for the bridge.** Mosquitto add-on → Configuration → `logins`:
  `- username: aigw` / `password: <long random>`. (Or create a Home Assistant user `aigw`; the add-on accepts HA
  users too.) Restrict it if you use an ACL: subscribe `aigw/request/+`, `frigate/events`, `homeassistant/status`;
  publish `aigw/#` and `homeassistant/+/aigw/#`. A client that sends requests publishes `aigw/request/<model>` and
  subscribes `aigw/result/<model>/+` and `aigw/rejected/<model>/+` (or uses a v5 response topic under
  `aigw/response/`).
- **A hub client key, scoped to your models.** The bridge never uses a paid device (it sends `X-Max-Price: 0`).
  Leave the key's `shared` off, as it is by default, and only your own nodes serve it: with `shared` on, devices that
  others share with you in a group can serve it too.

  ```sh
  curl -H "Authorization: Bearer $ADMIN" \
       -d '{"name":"homeassistant","kind":"client","scopes":["bird-classifier"],"ratePerMinute":30,"dailyQuota":5000}' \
       https://<hub-host>/v1/admin/keys
  # → {"key":{…},"secret":"sk-aigw-…"}   the secret is shown once
  ```

  Check that the model is served by one of your nodes: `GET /v1/models` with that key lists it.
- **Frigate** (optional) publishing to the same broker (`mqtt:` in Frigate's config), and its API reachable from the
  bridge (e.g. `http://frigate:5000` on the same Docker network).

## 2. Run the bridge container

On the home server (next to Frigate / with access to the broker):

```sh
cd kinherd/mqtt-bridge
mkdir -p secrets && cp bridge.example.yaml bridge.yaml
echo 'sk-aigw-…'           > secrets/hub.key
echo '<mqtt password>'     > secrets/mqtt.password
# The container runs as uid:gid 65532:65532 (Dockerfile USER) and bind mounts keep the host owner:
# let group 65532 enter the directory and read the secrets, nobody else (chmod 600 would make them
# unreadable for the bridge; with umask 077 the directory itself is 700 and blocks the group too).
sudo chgrp 65532 secrets && chmod 750 secrets
sudo chgrp 65532 secrets/* && chmod 640 secrets/*
# With rootless Docker, Podman or userns-remap the container gid maps to another host gid: use that one instead.
$EDITOR bridge.yaml        # hub.url, mqtt.url, models, frigate.url + rules
docker compose run --rm mqtt-bridge -check   # → config ok
docker compose up -d --build
docker compose logs -f     # "mqtt connected"
```

Minimal `bridge.yaml`:

```yaml
hub:
  url: https://<hub-host>
  keyFile: /run/secrets/aigw/hub.key
mqtt:
  url: mqtt://<home-assistant-ip>:1883     # core-mosquitto:1883 only inside Home Assistant OS's network
  username: aigw
  passwordFile: /run/secrets/aigw/mqtt.password
models: [bird-classifier]
frigate:
  url: http://frigate:5000
  rules:
    - name: birds
      model: bird-classifier
      labels: [bird]
      cameras: [garden]
      minScore: 0.6
```

A plain `http://<host LAN address>:8080` as the hub's address needs `allowPlainHTTP: true` under `hub:`, because the key then
travels unencrypted. The Compose files of the hub open port 8080 on `127.0.0.1` only; its `.env` opens it to the home network:
`AIGW_LISTEN=:8080` for `server/docker-compose.yml`, `AIGW_HTTP_PUBLISH=0.0.0.0:8080` for `deploy/docker-compose.yml`.

`{"url": …}` requests may fetch from Frigate only its event snapshots (`/api/events/<id>/snapshot.jpg`); anything
else on the Frigate host (config, clips, recordings, other paths) is refused with `url_not_allowed`. To allow more,
list the paths, `*` standing for one id or camera name:

```yaml
frigate:
  allowedPaths: [/api/events/*/thumbnail.jpg, /api/*/latest.jpg]
```

The container needs no ports and no volume (nothing is stored; images stay in memory for one request). Its Docker
healthcheck (`kinherd-mqtt-bridge healthcheck`, built into the image and the compose file) reports *unhealthy* while
the bridge is not connected to the broker: `docker compose ps` shows it.

## 3. What appears in Home Assistant

Within seconds, Settings → Devices & services → MQTT shows a device **Kinherd** with, per model in `models` and
per Frigate rule × camera:

| Entity (typical id) | What it shows |
|---|---|
| `sensor.kinherd_bird_classifier` | top label of the last request on `aigw/request/bird-classifier`; attributes `score`, `labels`, `servedBy`, `ms`, … |
| `event.kinherd_bird_classifier_result` | fires on every result (`event_type: result`) or error (`event_type: error`) |
| `sensor.kinherd_garden_birds` | last species seen by the `birds` rule on camera `garden`; attributes include `camera`, `frigateLabel`, `id` (the Frigate event id) |
| `event.kinherd_garden_birds_result` | fires once per Frigate event |

The exact entity ids depend on HA's naming; check Developer tools → States. All entities go *unavailable* when the
bridge stops (MQTT Last Will).

**Updating from a bridge that called the device "AI Gateway":** only the shown name changes. Entities you already have
keep their ids (`sensor.ai_gateway_…`), and so do your automations, dashboards and history. Entities added after the
update (a new model or camera) get ids with `kinherd`. So in the examples below use the id that *your* Home Assistant
shows. A device you renamed yourself keeps your name.

A model without labels (an embedding model such as CLIP) gives a sensor with the state `ok`; large outputs like the
embedding vector are summarised in the attributes (`{"omitted": true, "length": 768, …}`) because HA does not
store attributes over 16 KB. The full vector is on `aigw/result/<model>/<id>`.

![The bridge's device in Home Assistant, under its earlier name "AI Gateway"](assets/ha-test/01-device-entities.png)

Try it without Frigate:

```sh
mosquitto_pub -h <broker> -u aigw -P '<password>' -t aigw/request/bird-classifier -f robin.jpg
mosquitto_sub -h <broker> -u aigw -P '<password>' -t 'aigw/result/#' -v
# aigw/result/bird-classifier/3f9c… {"ok":true,"label":"robin","score":0.93,…}
```

## 4. Example automations

The first and third assume a classifier (a result with `label` and `score`). State triggers on the event entities
need `not_from: unavailable`: HA restores an event entity's last state after a restart or a bridge reconnect, and
without it the automation fires again for an old event.

Notify with the species and Frigate's snapshot when the garden camera sees a bird (event entity trigger):

```yaml
alias: Bird at the feeder
triggers:
  - trigger: state
    entity_id: event.kinherd_garden_birds_result
    not_from: unavailable   # not again after an HA restart or a bridge reconnect
conditions:
  - condition: template
    value_template: >
      {{ trigger.to_state.attributes.event_type == 'result'
         and trigger.to_state.attributes.score | float(0) >= 0.6 }}
actions:
  - action: notify.mobile_app_my_phone
    data:
      title: "{{ trigger.to_state.attributes.label | replace('_', ' ') | title }} in the garden"
      message: "{{ (trigger.to_state.attributes.score * 100) | round }} % sure"
      data:
        image: "/api/frigate/notifications/{{ trigger.to_state.attributes.id }}/snapshot.jpg"  # needs the Frigate integration
mode: queued
```

The same with a plain MQTT trigger (no entity needed), e.g. to log every car colour seen in the driveway:

```yaml
alias: Driveway car log
triggers:
  - trigger: mqtt
    topic: aigw/event/frigate/cars/driveway
    value_template: "{{ value_json.event_type }}"
    payload: result
actions:
  - action: logbook.log
    data:
      name: Driveway
      message: >
        {{ trigger.payload_json.label | default('no label') }}
        ({{ trigger.payload_json.score | default(0) | round(2) }}, {{ trigger.payload_json.servedBy }})
```

(The `default`s keep it working with a model that returns no label, e.g. an embedding.)

Alert when the bridge reports errors (hub down, node offline):

```yaml
alias: Kinherd errors
triggers:
  - trigger: state
    entity_id: event.kinherd_garden_birds_result
    not_from: unavailable
conditions:
  - "{{ trigger.to_state.attributes.event_type == 'error' }}"
actions:
  - action: persistent_notification.create
    data:
      title: Kinherd
      message: "{{ trigger.to_state.attributes.error.code }}: {{ trigger.to_state.attributes.error.message }}"
mode: single
```

## Troubleshooting

| Symptom | Check |
|---|---|
| No device in HA | `docker compose logs`: `mqtt connect failed` → URL, user, password; MQTT integration discovery enabled (prefix `homeassistant`) |
| Errors `model_not_found` | the model is not on an online node of yours, or not in the key's `scopes` (both look the same) |
| Errors `busy` / `expired` | too many events: raise `limits.queueSize`/`workers`, narrow the Frigate rule (`labels`, `zones`, `minScore`) |
| Errors `image_not_found` / `fetch_failed` | `frigate.url` reachable from the container? Snapshots enabled for that camera in Frigate? |
| Errors `duplicate_request_running` / `duplicate_request_done` / `duplicate_request_mismatch` | the request reused a JSON `id` seen in the last `limits.dedupeTTLMin` minutes: the model runs once per id ([MQTT-BRIDGE.md](MQTT-BRIDGE.md#limits-backpressure-retries-idempotency)); send a new id per request |
| Error `url_not_allowed` for a Frigate URL | only `/api/events/<id>/snapshot.jpg` is allowed by default; add the path to `frigate.allowedPaths` |
| `quota_exceeded` | the key's `dailyQuota`; raise it on the hub |
| Container *unhealthy* | not connected to the broker: `docker compose logs` (`mqtt connect failed`, `mqtt connection lost`) |
| An automation fires again after an HA restart | its state trigger lacks `not_from: unavailable` (section 4) |
| Recorder warning "State attributes … exceed maximum size" | a bridge older than Nov 2026 (no compact HA payloads); update it |
