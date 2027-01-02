# Trusted groups: sharing devices with family and friends

Trusted groups let people who know each other share devices on one hub, with no credits and no strangers. The
feature is part of the free core.

## How it works

- An **account** ([ACCOUNTS.md](ACCOUNTS.md)) creates a group at `/account/groups` and invites other accounts on
  the same hub by their account name (at most 20 members).
- The invited person sees the invitation, with a plain statement of what joining means, and **joins** or declines.
  A member can leave at any time; the group's owner can remove members or delete the group.
- The group's owner **shares** some of their devices, optionally only some models (globs such as `clip-*`).
- A member's client key uses shared devices only when it was created with **"May use devices shared with me"**
  (off by default). The member's own devices always come first; a shared device is tried only when none of
  theirs can serve the model.
- The page **Try it** uses shared devices without a key, once the member turns on "Ask other people's devices too".
  The switch is off each time the page opens.
- A shared device must report **owner protections** (the Android app and `kinherd-node` do), so it pauses for group
  members exactly as it does for its owner (charging, idle, screen off, thermal, data cap).
- Group traffic is **free**: no credits move. Usage counts against the member's own account limits.
- The operator's admin key never runs on group devices; the operator manages accounts, not their groups.

## What the device's owner can see

The device runs the member's requests, so a member trusts the device's owner. The hub does not show members'
payloads to the device's owner in the dashboard, but a modified node could read them. A client that seals its requests
([E2E.md](E2E.md)) hides the content from the hub and from everything in between. The device that runs the model still
sees it, so share only with, and join groups of, people you trust.

## Data model

```
groups_        id, owner_id, name, created_at
group_members  group_id, owner_id, status invited|active, invited_at, joined_at
group_shares   group_id, key_id (a node key of the group's owner), models
keys.shared    the client key may use shared devices
```

`groups.enabled` / `AIGW_GROUPS` (default true; needs `accounts.enabled`) turns the feature on or off. Every
change is an account event (`group-created`, `group-invited`, `group-joined`, `group-shared`, …).

## Provision requests

A group's owner can ask the members to run one exact signed recipe on their devices; members opt their own devices
in with their own limits. Off by default (`groups.provision`); see [PROVISION.md](PROVISION.md).
