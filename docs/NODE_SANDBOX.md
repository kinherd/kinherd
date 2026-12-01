# Running the Linux node in a strict systemd sandbox

This is a recipe, not a supported install mode: nothing in the node or its installer writes these files for you.
It runs `kinherd-node` (node-linux/) as a **system** service with `DynamicUser=yes`, a read-only operating system,
no access to home directories or devices, and network access to the hub only.

Items marked **to verify on a test machine** come from reading the code and the systemd documentation and have not
been tried on a real install yet.

## Who it is for, and the trade-off

| | User unit (default) | Sandboxed system unit (this page) |
|---|---|---|
| Installed by | `kinherd-node install`, no root | root, by hand |
| Runs as | your own user, while you are logged in (or with linger) | a throwaway UID allocated by systemd at each start |
| Sees | your home directory and everything your user can read | its own state directory, read-only `/usr` and `/etc`, nothing else |
| Network | anything your user can reach | the hub only (through a local proxy, see [Network](#network-hub-only)) |
| Self-update | yes (signed, with trial run and rollback; [UPDATES.md](UPDATES.md#linux-node-self-update)) | off by default: you update the binary ([Updates](#updates)) |
| Chat models (llama-server) | started and sandboxed by the node ([LLM.md](LLM.md#sandbox)) | a separate llama-server unit the node uses by `url` ([Chat models](#chat-models)) |
| Idle detection | logind idle hint + input interrupts | input interrupts and CPU load only (no login session) |

Use the system unit on a machine that does nothing but serve (a home server, a spare mini PC, a VM) and where you
want the strongest containment the kernel offers without containers. On a personal laptop or desktop keep the
default user unit: it needs no root, the guest policy works best there, and the node updates itself.

### What the default user unit already does

`node-linux/dist/kinherd-node.service`, installed to `~/.config/systemd/user/kinherd-node.service`:

- lowest priority: `Nice=19`, `CPUSchedulingPolicy=idle`, `IOSchedulingClass=idle`, `CPUWeight=1`, `IOWeight=1`
  (the node also lowers its own threads: `internal/guest/priority_linux.go`);
- a memory cap: `MemoryHigh=1280M`, `MemoryMax=1536M`, `MemorySwapMax=0` (rewritten from `nodeMemoryMaxMB` when chat
  models are configured);
- `NoNewPrivileges=yes`, `LockPersonality=yes`, `UMask=0077`;
- `Restart=on-failure` after 15 s.

A user manager cannot drop capabilities, filter IP addresses (no cgroup BPF) or hide your files from a process that
runs as you, which is why the user unit stops there. The node compensates for llama-server, which it runs in a
much tighter sandbox of its own (systemd transient user service or bubblewrap; LLM.md "Sandbox").

## What the node touches at run time

This is what the sandbox has to allow; everything else is denied. References are to `node-linux/`.

**Files**

| Path | Access | Why (code) |
|---|---|---|
| config dir: `config.json`, `credentials.json` (token, hub pin, trusted keys, LAN endpoints), `sealing.json`, job keys | read-write | `internal/config/config.go` (`DefaultPaths`, `SaveCredentials`); the node rewrites credentials when the hub announces new LAN endpoints (`internal/node/node.go`, `OnLAN`) and rotates sealing job keys weekly (`internal/jobkey`) |
| data dir: `models/<id>/` packages, `cache/` generated reference models, `probe.json` | read-write | `config.Paths.Models`, `Paths.Cache`; recipe installs stage and rename here (`internal/pkg/install.go`) |
| state dir: `status.json`, `recipes.json`, `update.json`, `update/<release>/` staging | read-write | `internal/node`, `internal/update/update.go` |
| the binary's directory | write only for self-update | `cmd/kinherd-node/update.go` (`newUpdater` checks `W_OK` on it and turns updates off otherwise) |
| TFLite C library | read, `dlopen` | `internal/runtime/tflite_linux.go`: `tfliteLibrary` / `$AIGW_TFLITE_LIB`, else next to the binary, `./lib`, `~/.local/lib[/aigw-node]`, the loader path |
| `/proc/stat`, `/proc/interrupts`, `/proc/meminfo`, `/proc/cpuinfo`, `/proc/self/*`, `/proc/<child>/stat` | read | guest policy CPU load and input activity (`internal/guest/signals.go`), probe (`internal/probe`) |
| `/sys/class/power_supply`, `/sys/class/thermal`, `/sys/devices/system/cpu`, other `/sys` probe reads | read | guest policy (AC, temperature) and the device probe ([DEVICE_PROBE.md](DEVICE_PROBE.md)) |
| `/dev/dri/renderD*`, `/dev/accel*`, `/dev/kfd`, `/dev/nvidia*` | opened read-write by the probe only to report them as usable | `internal/probe/env.go` (`Access`); the node itself has no GPU or NPU backend (README "GPU/NPU backends later") |
| `/tmp` | temporary directories for a managed llama-server's socket | `internal/llm/server.go` (not used in this mode) |

All three directories are XDG paths under the home directory by default. `AIGW_NODE_HOME=/dir` (or
`KINHERD_NODE_HOME`, which `internal/envcompat` maps onto it) puts them at `/dir/config`, `/dir/data` and
`/dir/state`, which is what this recipe uses. The node has no XDG cache directory and writes no log files: it logs to
stderr, which goes to the journal. So the unit has a `StateDirectory=` and no `CacheDirectory=` or `LogsDirectory=`.

**Child processes**

- `loginctl show-user <uid>` every few seconds for the logind idle hint (`internal/guest/signals.go`). For a dynamic
  UID with no login session it fails, and the node falls back to `/proc/interrupts` and CPU load.
- The probe runs `lspci`, `vulkaninfo`, `clinfo`, `nvidia-smi`, `rocminfo` and similar from `$PATH` when they exist,
  8 s timeout each (`internal/probe/env.go`). Missing tools only make the probe less precise.
- Managed chat models: `llama-server`, through `systemd-run --user`, `bwrap` and `kinherd-node llm-exec`
  (`internal/llm/sandbox_run.go`). Not used in this mode; see [Chat models](#chat-models).
- Self-update: the staged new binary runs `version` and a trial `run --update-trial 3m`, then the node re-execs
  itself (`internal/update/update.go`, `cmd/kinherd-node/update.go` `reexec`; same PID under systemd).
- The node refuses to run as root except for `probe` and `version` (`cmd/kinherd-node/main.go`); a dynamic user is
  not root, so this is fine.

**Network**

| Connection | Where to | Code |
|---|---|---|
| node link: one outbound WebSocket, `wss://<hub>/v1/nodes/connect` | the hub, public URL; LAN endpoints first when the hub advertised them in `welcome` | `internal/hub/link.go` ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)) |
| LAN endpoint health checks, `https://<lan-host>:<port>/healthz` | the hub's LAN listener | `internal/hub/lan.go` |
| pairing (device flow) | the hub | `internal/hub/pairing.go` ([PAIRING.md](PAIRING.md)) |
| packages from recipes, `/v1/packages/<id>/<version>/<file>` | the hub (origin of the link URL) | `internal/node/recipes.go` (`httpBase`), `internal/pkg/install.go` |
| revocation list, `/v1/revocations` | the hub | `internal/node/revocation.go` ([REVOCATION.md](REVOCATION.md)) |
| update manifest and artifacts, `/updates/…` | the hub, LAN endpoints first | `internal/update/update.go` (`Sources`) ([UPDATES.md](UPDATES.md)) |
| mDNS browse for `_aigw._tcp` (UDP multicast) | the LAN | `internal/discover/discover.go`; used by `pair` without a hub name and when every remembered LAN endpoint fails; `AIGW_MDNS=off` turns the second use off (`internal/node/node.go`) |
| llama-server | `127.0.0.1` or a unix socket | `internal/llm` |

Every hub request goes through `hub.HTTPClient` (`internal/hub/pin.go`): TLS pinned to the certificate from
pairing when there is one, no redirects, and the standard Go proxy settings (`HTTPS_PROXY`, `NO_PROXY`). Release
downloads from GitHub are done by `install.sh`, never by the running node. The Linux node **opens no listening
port**: direct connections ([DIRECT.md](DIRECT.md)) are not implemented in it, and its only `net.Listen` picks a free
localhost port for a TCP llama-server (`internal/llm/server.go` `freePort`).

## Layout used here

| Path | Owner | Contents |
|---|---|---|
| `/usr/local/bin/kinherd-node` | root, 0755 | the binary (from a release; check it with `SHA256SUMS`, [UPDATES.md](UPDATES.md#signed-sha256sums)) |
| `/usr/local/lib/kinherd-node/libtensorflowlite_c.so` | root, 0644 | the TFLite C library from the same release |
| `/var/lib/kinherd-node` → `/var/lib/private/kinherd-node` | the dynamic user, 0700 | `config/`, `data/`, `state/` (created by systemd) |
| `/etc/systemd/system/kinherd-node-sandboxed.service` | root | the unit below |

Do not install the user unit on the same machine with the same hub pairing: two nodes would share one identity.

## The unit

`/etc/systemd/system/kinherd-node-sandboxed.service`:

```ini
# SPDX-License-Identifier: Apache-2.0
# Kinherd Linux node as a strictly sandboxed system service (docs/NODE_SANDBOX.md).
[Unit]
Description=Kinherd model node (system service, strict sandbox)
Documentation=https://github.com/kinherd/kinherd/blob/main/docs/NODE_SANDBOX.md
Wants=network-online.target
After=network-online.target squid.service

[Service]
Type=simple
ExecStart=/usr/local/bin/kinherd-node run
Restart=on-failure
RestartSec=15

# --- identity and files ---
DynamicUser=yes
# a fixed name, so `systemd-run -p User=kinherd-node …` (pairing, status) gets the same UID
User=kinherd-node
StateDirectory=kinherd-node
StateDirectoryMode=0700
Environment=KINHERD_NODE_HOME=%S/kinherd-node
Environment=KINHERD_TFLITE_LIB=/usr/local/lib/kinherd-node/libtensorflowlite_c.so
# no LAN discovery: the node may only talk to the hub (see "Network")
Environment=KINHERD_MDNS=off
# every hub connection goes through the local allow-list proxy
Environment=HTTPS_PROXY=http://127.0.0.1:3128
UMask=0077

# --- priority and memory (as the user unit) ---
Nice=19
CPUSchedulingPolicy=idle
IOSchedulingClass=idle
CPUWeight=1
IOWeight=1
# keep above config.json memoryLimitMB (+256 MB)
MemoryHigh=1280M
MemoryMax=1536M
MemorySwapMax=0
TasksMax=256
OOMScoreAdjust=500

# --- file system ---
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
# the node never runs or maps code from its own files when self-update is off
NoExecPaths=/var/lib/private/kinherd-node /tmp /var/tmp /dev/shm
PrivateDevices=yes
ProtectProc=invisible
# not ProcSubset=pid: the guest policy reads /proc/stat, /proc/interrupts, /proc/meminfo
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
PrivateUsers=yes
PrivateIPC=yes
KeyringMode=private
RemoveIPC=yes

# --- privileges ---
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
RestrictSUIDSGID=yes
RestrictNamespaces=yes
RestrictRealtime=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged
SystemCallFilter=~io_uring_setup io_uring_enter io_uring_register process_vm_readv process_vm_writev process_madvise keyctl add_key request_key kcmp pidfd_getfd userfaultfd
SystemCallErrorNumber=EPERM

# --- network: loopback only (the proxy, a local resolver, a local llama-server) ---
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
IPAddressDeny=any
IPAddressAllow=localhost

[Install]
WantedBy=multi-user.target
```

Why each choice, where it is not obvious:

- **`DynamicUser=yes`** implies `ProtectSystem=strict`, `ProtectHome=read-only`, `NoNewPrivileges=`,
  `RestrictSUIDSGID=` and `RemoveIPC=`; they are written out anyway so the unit reads the same without that
  knowledge. `ProtectHome=yes` hides home directories instead of showing them read-only.
- **`KINHERD_NODE_HOME`** keeps config, data and state together in the one directory systemd creates and chowns
  for the dynamic user. The config directory has to be writable (credentials and sealing keys change at run time),
  so `ConfigurationDirectory=` (root-owned) does not fit.
- **`PrivateDevices=yes`**: the node computes on the CPU only (TFLite + XNNPACK). The probe then reports no GPU or
  NPU as usable, which is accurate for this node. A narrow `DeviceAllow=` is needed only for llama-server on a GPU,
  and that runs in its own unit ([Chat models](#chat-models)).
- **`MemoryDenyWriteExecute=yes`**: Go compiles ahead of time and its runtime generates no code; purego calls into
  the library through trampolines that are part of the binary; the TFLite C library is mapped from its file like
  any shared library. XNNPACK's old JIT is not built in by `release/build-tflite.sh` (no JIT flag; it was removed
  upstream). **To verify on a test machine** with a distribution's `libtensorflow-lite` (Debian 2.14) as well as the
  release library: a library with text relocations or a JIT would fail to load or crash. Any GPU driver would break
  under it, which is another reason the node gets no GPU here.
- **`SystemCallFilter=`**: `@system-service` minus `@privileged` (setuid and capability changes, chown, mount
  helpers, clock, swap, reboot, module and raw I/O calls: the node uses none) minus calls the node's own llama-server
  sandbox also refuses (`internal/llm/sandbox.go` `systemdDenied`): io_uring, other processes' memory, keyrings,
  `kcmp`, `pidfd_getfd`, plus `userfaultfd`. **`@resources` is kept on purpose**: the node lowers its own threads
  with `setpriority`, `ioprio_set` and `sched_setattr` (`internal/guest/priority_linux.go`); without them it only
  logs a warning, since the unit already sets the same priority. `memfd_create` is kept (not needed by the node,
  but not worth the risk of breaking a library loader). `EPERM` instead of killing the process: the node reports
  failed calls instead of dying.
- **`RestrictNamespaces=yes`** works because the node does not start bubblewrap in this mode. It would break a
  managed llama-server (`llm` entries without `url`): see [Chat models](#chat-models).
- **`RestrictAddressFamilies=`**: `AF_UNIX` for the journal and `loginctl` (D-Bus), `AF_INET`/`AF_INET6` for the
  proxy. No `AF_NETLINK`: the pure-Go resolver does not need it, and the only user of interface lists is mDNS,
  which is off. **To verify on a test machine**: pairing and the probe run without netlink.
- **`PrivateUsers=yes`**: the node needs no other UID. Root-owned `/sys` and `/proc` files stay readable.
  **To verify on a test machine** together with `ProtectProc=invisible` (the CPU accounting of the guest policy
  reads `/proc/<pid>/stat` of its own children only).
- **`NoExecPaths=/var/lib/private/kinherd-node`**: with `DynamicUser=` the state directory's real path is under
  `/var/lib/private/`. Models are TFLite flat buffers, read and mapped without execute permission. Remove this line
  for the self-update variant ([Updates](#updates)), which runs the staged binary from the state directory.
  **To verify on a test machine** that the path is the one systemd mounts (`%S/kinherd-node` is a symlink to it).
- **Memory**: `MemoryMax=` must stay above `memoryLimitMB` + 256 MB (`config.json`), as with the user unit.
  `OOMScoreAdjust=500` lets the kernel pick the node before system services under memory pressure.

### Settings left off, and why

| Setting | Why not |
|---|---|
| `ProcSubset=pid` | hides `/proc/stat`, `/proc/interrupts`, `/proc/meminfo`, `/proc/cpuinfo`, which the guest policy and probe read (`internal/guest/signals.go`, `internal/probe/cpu.go`, `internal/llm/sandbox.go` `memTotalMB`) |
| `PrivateNetwork=yes` | the node needs the proxy on the host's loopback; a private network namespace has its own loopback only (a socket-activated proxy bridged in would work, but is more moving parts than `IPAddressDeny=`) |
| `CacheDirectory=`, `LogsDirectory=` | the node uses neither (its cache is `data/cache` inside the state directory; logs go to the journal) |
| `SystemCallFilter=~@resources` | removes the calls the node uses to lower its own priority (above) |
| `ProtectHome=read-only` | `yes` is stricter, and the node reads nothing in home directories in this layout |

## Network: hub only

`IPAddressAllow=` / `IPAddressDeny=` filter by IP prefix (cgroup BPF, in the kernel, for `AF_INET`/`AF_INET6`).
A hub behind a CDN has many addresses that change without notice, so "only the hub" cannot be written as a fixed
prefix list. There are three honest options.

### (a) `IPAddressAllow=` the hub's addresses (fragile)

```ini
IPAddressDeny=any
# a hub with a fixed address (no CDN), and the local resolver
IPAddressAllow=localhost 203.0.113.10
```

Works when the hub has a fixed IP (a server you run without a CDN), or when the CDN publishes its ranges, in which
case you allow every customer of that CDN, not your hub. The node resolves the hub name itself, so the resolver
must be reachable: on systemd-resolved machines `/etc/resolv.conf` points at `127.0.0.53` (covered by
`localhost`); otherwise add the resolver's address. Remove `HTTPS_PROXY` from the unit. When the hub's address
changes, the node stops connecting until you edit the unit.

### (b) Egress only through a local allow-list proxy (recommended)

The unit allows loopback only; a small HTTP `CONNECT` proxy on `127.0.0.1:3128` lets through `CONNECT` to the hub's
host name (and its LAN listener) and nothing else. This is the unit above.

Why this one:

- The allow-list is by **host name**, which is what actually identifies the hub behind a CDN; no address list to
  keep in sync.
- The node never resolves names: Go's HTTP client sends `CONNECT hub.example.com:443` to the proxy, and the proxy
  resolves. The node needs no access to a DNS server.
- TLS stays end to end. The tunnel carries the node's own TLS session, so the certificate pin from pairing and the
  system trust check apply as before (`internal/hub/pin.go`); the proxy sees the host name and traffic volume, not
  the content.
- Bypassing the proxy fails in the kernel: a direct connect to any non-loopback address is refused by
  `IPAddressDeny=any`.
- All node traffic already honours `HTTPS_PROXY`: `hub.HTTPClient` clones Go's default transport, and the
  WebSocket dial uses that client (`internal/hub/link.go`). The connection to llama-server sets `Proxy = nil` and
  loopback is never proxied anyway (`internal/llm/server.go`). **To verify on a test machine** that the WebSocket
  upgrade goes through the `CONNECT` tunnel (coder/websocket over `http.Transport`).

Costs: one more daemon, and the proxy itself has network access (sandbox it too; most distributions ship squid and
tinyproxy units with some hardening). Any local process can use the proxy, but it only reaches the hub.

Squid, as a dedicated instance (`/etc/squid/squid.conf` on a machine that uses squid only for this):

```
# Only CONNECT from this machine to the Kinherd hub.
http_port 127.0.0.1:3128
acl from_here src 127.0.0.1/32 ::1
acl CONNECT method CONNECT
acl hub_name dstdomain hub.example.com
acl hub_port port 443
# the hub's LAN listener, if its welcome advertises one (kinherd-node status shows the link URL)
acl hub_lan dst 192.0.2.10/32
acl hub_lan_port port 8443
http_access allow from_here CONNECT hub_name hub_port
http_access allow from_here CONNECT hub_lan hub_lan_port
http_access deny all
cache deny all
via off
forwarded_for delete
```

Tinyproxy works too (`Listen 127.0.0.1`, `Port 3128`, `ConnectPort 443`, a `Filter` file with `^hub\.example\.com$`,
`FilterDefaultDeny Yes`); its filter option names changed between 1.10 and 1.11, and whether the filter applies to
`CONNECT` requests in your version is **to verify on a test machine**.

LAN endpoints: when the hub's `welcome` lists LAN endpoints, the node dials them first (`internal/hub/link.go`).
Through the proxy that works only if the proxy allows them (the `hub_lan` lines). Without those lines the LAN dial
gets a 403, the node uses the public URL, and it re-checks the LAN endpoint with a backoff from 2 min up to
30 min (`FailbackEvery`, `FailbackMax`): harmless, a few log lines. The same applies to update downloads, which
try LAN endpoints first.

### (c) nftables, matching the unit's cgroup

systemd 255+ can put the unit's cgroup into an nftables set at start (`NFTSet=`), so a rule can match the node's
sockets; a timer refreshes a set of the hub's resolved addresses.

```
# /etc/nftables.d/kinherd.nft (loaded before the unit starts)
table inet kinherd {
    set node_cg { type cgroupsv2; }
    set hub4 { type ipv4_addr; flags timeout; }
    set hub6 { type ipv6_addr; flags timeout; }
    chain out {
        type filter hook output priority filter; policy accept;
        socket cgroupv2 level 2 @node_cg oif "lo" accept
        socket cgroupv2 level 2 @node_cg ip daddr @hub4 tcp dport 443 accept
        socket cgroupv2 level 2 @node_cg ip6 daddr @hub6 tcp dport 443 accept
        socket cgroupv2 level 2 @node_cg reject
    }
}
```

```ini
# in kinherd-node-sandboxed.service, instead of IPAddressDeny=/IPAddressAllow= and HTTPS_PROXY
NFTSet=cgroup:inet:kinherd:node_cg
```

```sh
# kinherd-hub-set.sh, run by a timer every few minutes
for ip in $(getent ahostsv4 hub.example.com | awk '{print $1}' | sort -u); do
  nft add element inet kinherd hub4 "{ $ip timeout 1h }"
done
for ip in $(getent ahostsv6 hub.example.com | awk '{print $1}' | sort -u); do
  nft add element inet kinherd hub6 "{ $ip timeout 1h }"
done
```

The node must resolve the hub itself, so the local resolver must be allowed (loopback, above). Weak points: the CDN
can hand the node an address the timer has not seen yet (different resolver, TTL shorter than the timer), so
connections fail at random; `level 2` assumes the unit sits directly in `system.slice`; systemd ignores failures
to fill the set, so a missing table silently leaves the node unfiltered (the `policy accept` chain). Use it only
when a proxy is not an option.

### DNS, discovery and listening ports in this mode

- **DNS**: with the proxy the node needs none. `IPAddressAllow=localhost` still lets it reach a resolver on
  loopback (`127.0.0.53`); it cannot reach any other resolver.
- **mDNS / LAN discovery: off** (`KINHERD_MDNS=off`; multicast is outside `localhost` anyway). Always pair with an
  explicit hub name: `pair` without one browses mDNS.
- **Listening ports: none.** The node opens none (above). `IPAddressDeny=any` also drops inbound packets from
  anywhere but loopback, so nothing could be served to the LAN even by mistake.

## Pairing and day-to-day commands

The commands must run as the same dynamic user with the same environment. With `User=kinherd-node` in the unit, a
transient unit with the same `User=` and `DynamicUser=yes` gets the same UID while the service runs (**to verify on
a test machine**; if the UID differs, systemd re-chowns the state directory at the next start of the service).

```sh
NODE=(-p DynamicUser=yes -p User=kinherd-node -p StateDirectory=kinherd-node
      -p IPAddressDeny=any -p IPAddressAllow=localhost -p ProtectHome=yes
      -E KINHERD_NODE_HOME=/var/lib/kinherd-node -E KINHERD_MDNS=off
      -E HTTPS_PROXY=http://127.0.0.1:3128)

sudo systemctl stop kinherd-node-sandboxed
sudo systemd-run --pty --wait --collect "${NODE[@]}" \
  /usr/local/bin/kinherd-node pair hub.example.com --publisher <keyId>
sudo systemctl enable --now kinherd-node-sandboxed

sudo systemd-run --pipe --wait --collect "${NODE[@]}" /usr/local/bin/kinherd-node status
journalctl -u kinherd-node-sandboxed -f
```

`config.json` lives at `/var/lib/private/kinherd-node/config/config.json`. Write it owned by the dynamic user, for
example `sudo install -m 0600 -o "$(stat -c %u /var/lib/private/kinherd-node)" -g "$(stat -c %g
/var/lib/private/kinherd-node)" config.json /var/lib/private/kinherd-node/config/`, then restart the unit. Suggested
keys for this mode:

```json
{
  "autoUpdate": false,
  "memoryLimitMB": 1024,
  "policy": { "requireAC": true, "requireIdle": true, "idleMinutes": 10 }
}
```

On a dedicated machine with no one at the keyboard, `"requireIdle": true, "idleMinutes": 0` serves at once and still
backs off under other CPU load (README "Being a good guest"). There is no logind idle hint for a dynamic user
(`loginctl show-user` fails without a session), so input activity comes from `/proc/interrupts` only.

`kinherd-node install`, `up` and `uninstall` manage the **user** unit and do not apply here. To remove everything:
`systemctl disable --now kinherd-node-sandboxed`, delete the unit file, `rm -r /var/lib/private/kinherd-node`, and
revoke the node on the hub.

## Updates

The node updates itself only when it can write the directory of its own binary (`cmd/kinherd-node/update.go`
`newUpdater`). Under `ProtectSystem=strict`, `/usr/local/bin` is read-only, so **self-update is off** and
`kinherd-node status` says why. `"autoUpdate": false` in `config.json` makes that explicit.

**Recommended: update the binary as root.** Download the release, check it against the signed `SHA256SUMS`
(`kinherd-node verify-sums`, [UPDATES.md](UPDATES.md#signed-sha256sums)), install it and the TFLite library to
`/usr/local/…`, `systemctl restart kinherd-node-sandboxed`. A distribution package or configuration management does
the same. You lose the node's trial run and automatic rollback; keep the previous binary to go back by hand.

**Variant: self-update inside the state directory.** Install the binary as
`/var/lib/private/kinherd-node/bin/kinherd-node` (owned by the dynamic user), point `ExecStart=` and
`KINHERD_TFLITE_LIB` there, and drop `NoExecPaths=` for the state directory: the updater stages the new release in
`state/update/<release>/`, runs it there for the trial, renames it over the old binary (keeping `.prev`) and
re-execs it with the same PID (UPDATES.md "Linux node self-update"). The cost: a compromised node can replace its own
binary and keep control across restarts; the signature check protects the update channel, not a running process
that is already compromised. Also, the updater replaces the TFLite library only at `~/.local/lib/aigw-node/`, which
does not exist for a dynamic user (its home is `/`), so a release with a new library needs a manual library update.
Whether `ExecStart=` under `/var/lib/private` starts cleanly with `DynamicUser=` is **to verify on a test machine**.

## Chat models

Managed chat models (`llm` entries in `config.json` without `url`) do not work well inside this unit: the node's
llama-server sandbox needs a systemd user manager (there is none for a dynamic user) or bubblewrap (which needs user
namespaces and mount calls, refused by `RestrictNamespaces=yes` and `~@privileged`), see
`internal/llm/sandbox_run.go`. With `"sandbox": "auto"` the node would fall back to an unsandboxed llama-server in
its own cgroup, able to read the node's token and keys, and the model would serve its owner only; `"require"`
refuses to start it.

Instead run llama-server as its own system unit and give the node its address with `url` (LLM.md: loopback only;
the node only health-checks it). Example, CPU only:

```ini
# /etc/systemd/system/kinherd-llama.service
[Unit]
Description=llama-server for the Kinherd node (sandboxed)
Before=kinherd-node-sandboxed.service

[Service]
ExecStart=/opt/llama.cpp/bin/llama-server --model /srv/kinherd/models/model.gguf --host 127.0.0.1 --port 8080 --jinja --ctx-size 4096
DynamicUser=yes
User=kinherd-llama
Nice=19
CPUSchedulingPolicy=idle
IOSchedulingClass=idle
CPUWeight=1
IOWeight=1
MemoryMax=6G
MemorySwapMax=0
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
PrivateUsers=yes
PrivateIPC=yes
ProtectProc=invisible
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
NoNewPrivileges=yes
CapabilityBoundingSet=
RestrictNamespaces=yes
RestrictRealtime=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
IPAddressDeny=any
IPAddressAllow=localhost

[Install]
WantedBy=multi-user.target
```

```json
"llm": [{ "id": "local-chat", "url": "http://127.0.0.1:8080" }]
```

For a GPU: replace `PrivateDevices=yes` with `PrivateDevices=no`, `DevicePolicy=closed`,
`DeviceAllow=/dev/dri/renderD128 rw` (render node only, never `card*`; NVIDIA: `/dev/nvidiactl`, `/dev/nvidia0`,
`/dev/nvidia-uvm`), `SupplementaryGroups=render`, and remove `MemoryDenyWriteExecute=yes` (GPU drivers generate
code). Which device nodes and driver files a given stack needs is **to verify on a test machine**.

Trade-offs of this split: any local process can talk to llama-server on `127.0.0.1:8080`; llama-server keeps its
model loaded while the node is paused (the node does not stop a `url` server); and its CPU counts as *other* load
for the guest policy (the node excludes only processes it started: `internal/node/node.go` `llmPIDs`), so with
`requireIdle: true` a long generation can pause the node. On a dedicated box use `"requireIdle": false`. The hub
offers chat models from `config.json` to their owner only, in either mode (LLM.md "Sandbox").

## How to verify

1. **Exposure score.**

   ```sh
   systemd-analyze security kinherd-node-sandboxed.service
   ```

   Aim for an overall exposure of 2.0 or lower ("OK"). What remains is expected: IPv4/IPv6 sockets
   (`RestrictAddressFamilies=`), no `PrivateNetwork=`, `ProcSubset=` off. The exact number depends on the systemd
   version; **to verify on a test machine**.

2. **Properties in effect.**

   ```sh
   systemctl show kinherd-node-sandboxed -p DynamicUser -p User -p ProtectSystem -p ProtectHome -p PrivateDevices \
     -p PrivateTmp -p NoNewPrivileges -p CapabilityBoundingSet -p RestrictNamespaces -p MemoryDenyWriteExecute \
     -p RestrictAddressFamilies -p IPAddressDeny -p IPAddressAllow -p SystemCallFilter -p Environment
   ```

   `CapabilityBoundingSet=` must be empty, `IPAddressDeny=` `0.0.0.0/0 ::/0`, `IPAddressAllow=` `127.0.0.0/8 ::1/128`.

3. **No other host, no home, through the same restrictions.** A transient unit with the same properties:

   ```sh
   SBX=(-p DynamicUser=yes -p ProtectSystem=strict -p ProtectHome=yes -p PrivateTmp=yes -p PrivateDevices=yes
        -p RestrictAddressFamilies="AF_UNIX AF_INET AF_INET6" -p IPAddressDeny=any -p IPAddressAllow=localhost
        -E HTTPS_PROXY=http://127.0.0.1:3128)
   # through the proxy to another host: refused by the proxy (403)
   sudo systemd-run --pipe --wait --collect "${SBX[@]}" curl -sS -m 10 -o /dev/null -w '%{http_code}\n' https://example.org/
   # around the proxy: refused by the kernel (connect fails at once)
   sudo systemd-run --pipe --wait --collect "${SBX[@]}" curl -sS -m 10 --noproxy '*' https://example.org/
   # the hub: 200
   sudo systemd-run --pipe --wait --collect "${SBX[@]}" curl -sS -m 10 -o /dev/null -w '%{http_code}\n' https://hub.example.com/healthz
   # home directories: not there
   sudo systemd-run --pipe --wait --collect "${SBX[@]}" ls -la /home
   ```

   And against the running service itself: `sudo nsenter -t "$(systemctl show -p MainPID --value
   kinherd-node-sandboxed)" -m ls /home` shows an empty directory (the mount namespace; IP filtering is per cgroup
   and is covered by the tests above).

4. **It still pairs and serves.** `kinherd-node status` (above) shows the link `connected` to the hub URL, the
   models loaded and the guest decision; the hub's *Nodes* page lists the node online; run a test image (or a chat
   request) through the hub and watch `journalctl -u kinherd-node-sandboxed` and the proxy's access log, which
   should show only `CONNECT hub.example.com:443`. A recipe install (package download) and a sealed run are worth
   one test each.

5. **Nothing denied that matters.** Look for `EPERM`/`operation not permitted` and `SECCOMP` audit lines in the
   journal after a full day (probe, benchmark, recipe install, reconnects).

## What the sandbox does not protect

- **The data the node is given.** Jobs (images, prompts) and their answers pass through the node in clear text
  inside the process, also sealed jobs after they are opened ([E2E.md](E2E.md)). The sandbox limits where a
  compromised node can send them, not whether it can read them.
- **The hub connection.** The node holds a token for the hub and talks to it freely; a compromised node can do
  everything a node may do on the hub (advertise models, answer jobs wrongly). The allow-list proxy does not inspect
  what goes through the tunnel.
- **Its own state.** Token, sealing keys and installed models live in the writable state directory; a compromised
  node can read and change them. Revoke and re-pair after a suspected compromise.
- **The kernel.** Every filter here is enforced by the kernel; a kernel exploit reachable through the allowed system
  calls escapes all of it. Keep the kernel updated.
- **GPU drivers.** A llama-server unit with `/dev/dri` or `/dev/nvidia*` allowed exposes the GPU driver's large
  kernel attack surface to whatever runs there, and GPU memory is not cleared between processes by every driver.
- **Local users.** Other local processes can use the proxy (to the hub only) and a TCP llama-server.
- **Denial of service.** Memory and CPU are capped and deprioritised, but the node can still use its full share
  and the disk space of `/var/lib`.

## To verify on a test machine (summary)

- `MemoryDenyWriteExecute=yes` with the release TFLite library and with Debian's `libtensorflow-lite`.
- Pairing, probe and the link without `AF_NETLINK`; `PrivateUsers=yes` with `ProtectProc=invisible`.
- `NoExecPaths=` on `/var/lib/private/kinherd-node` takes effect and does not break model loading.
- The WebSocket upgrade through `HTTPS_PROXY`; squid/tinyproxy filtering of `CONNECT` by host name.
- A transient unit with the same `User=` and `DynamicUser=yes` shares the service's UID (pairing, status).
- The self-update variant with the binary under the state directory.
- The `systemd-analyze security` score on current systemd versions.
- GPU device lists for the llama-server unit per driver stack.
