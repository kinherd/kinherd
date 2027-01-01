---
title: "Routing"
description: "How the hub picks a node for each request, and what happens when one fails."
sidebar:
  order: 3
---

A client asks for a model by id (`POST /v1/models/{id}/run`, or `model` in an OpenAI request). The hub picks the node:

1. Only **online** nodes that **offer the model** are candidates.
2. Nodes where the model is already **loaded** come first.
3. Then the **lowest latency** for that model: an exponentially weighted moving average of measured round trips.
4. Then the **fewest jobs in flight**.

Two exceptions: a node that **failed** on the model (a 500 or 502 in the last 30 seconds, or a model in state `error`)
comes last, and when the best node is busy, a **free** one in the same state (loaded or not) goes first, unless it is more
than twice as slow.

A node runs at most `maxInFlight` jobs at once (default 2). Further requests wait up to 10 s for a free slot, then get
429 `busy`.

**Failover.** If a connection drops with jobs in flight, they are retried on another node with the model, else the client
gets 503. A node that answers 429 or 503 is full or cannot serve now: the job goes to another node if one is free, else
the client gets that answer. Neither happens once a part of the answer was delivered, nor for a sealed job, which only
its node can open. Every other answer of a node, even an error, is final, and so is a hub timeout (504).

People may also share devices with each other through groups: a shared device is tried only when none of the key owner's
own devices can serve the model.

**Answers** of the native API carry `servedBy` (the node) and `via` (the hub). The header `X-AIGW-Path` says `local` or
`cloud`; only a streamed chat whose first word took more than 45 seconds comes without it. Errors pass through unchanged, except that a node
answering 401/403 or garbage becomes 502 `peer_unavailable`.

**Loops** cannot happen: nodes never route, and a forwarded request carries `X-Gateway-Hop: 1`; a hop above 1 answers
508 `loop_detected`.

The [demo](/sandbox/) shows a simplified version of this rule with measured numbers from the registry.
