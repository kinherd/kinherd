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

When the best node is busy, a free one in the same state (loaded or not) goes first, unless it is more than twice as slow. A
node that failed on the model in the last 30 s comes last.

A node runs at most `maxInFlight` jobs at once (default 2). Further requests wait up to 10 s for a free slot, then get
429 `busy`. When a node itself answers that it is busy or cannot serve now (429 or 503), a free node gets the request instead.

**Failover.** If a connection drops with jobs in flight, they are retried on another node with the model, else the client gets
503. Any other answer of a node, even an error, is final, and so are a hub timeout (504) and an answer that has already begun.
A sealed request stays with the device it was sealed for.

People may also share devices with each other through groups: a shared device is tried only when none of the key owner's
own devices can serve the model.

**Answers** of the native API carry `servedBy` (the node) and `via` (the hub). The header `X-AIGW-Path` says `local` or
`cloud`; only a streamed chat whose first word took more than 45 seconds comes without it. Errors pass through unchanged, except that a node
answering 401/403 or garbage becomes 502 `peer_unavailable`.

**Loops** cannot happen: nodes never route, and a forwarded request carries `X-Gateway-Hop: 1`; a hop above 1 answers
508 `loop_detected`.

The [demo](/sandbox/) shows a simplified version of this rule with measured numbers from the registry.
