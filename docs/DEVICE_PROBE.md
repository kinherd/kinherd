# Device probe (probeVersion 1)

A **device probe** is a JSON document a node produces about its own hardware: OS, CPU and its AI-relevant
instruction sets, memory, disk, GPUs and NPUs, which compute APIs are actually usable, power and thermal state, and
a short micro-benchmark suite. It tells the hub (and later the public registry, which aggregates probes
anonymously) what a device can run and how fast, before any model is installed.

- Producer today: the Linux node (also on macOS, see *macOS* below), `kinherd-node probe` (node-linux/README.md), which also sends it in its `hello`
  ([NODE_PROTOCOL.md](NODE_PROTOCOL.md)). The schema is meant for every node kind; the Android node will fill the
  same fields (see *Android* below).
- Implementation: `node-linux/internal/probe` (schema in `types.go`), tested against fixture trees of an Intel
  laptop, a Raspberry Pi 5 and an AVX-512/AMX server (`internal/probe/testdata`).
- Sample: `node-linux/test/sample-probe-docker-arm64.json` (a Docker container on an Apple-silicon Mac).

## Rules

1. **Stable names.** Fields are never renamed or removed, and their unit or meaning never changes, within a
   `probeVersion`. New optional fields may appear at any time; consumers ignore fields they do not know. A breaking
   change gets `probeVersion: 2`.
2. **Units in names.** `…MB` (MiB), `…MHz`, `…Ms`, `…Sec`, `…C` (°C), `…Gflops` / `…Gops` (10⁹ operations per
   second, one multiply-add = 2 operations), `…GBps` (10⁹ bytes per second). Percent values are 0–100.
3. **Absent means unknown.** A field that could not be determined is omitted (or empty), never guessed. `false` /
   `0` mean "checked, and no".
4. **No personal or unit-identifying data.** Not collected, not even hashed: host name, user name, serial numbers
   (DMI `product_serial`/`board_serial`/`product_uuid`, the device tree's `serial-number`, `/proc/cpuinfo`
   `Serial`), MAC and IP addresses, disk/GPU UUIDs, file system paths (the data directory is reported only by its
   free/total space and file system type), mount points, kernel command line, installed packages, and exact
   timestamps (`takenAt` is truncated to the hour). Machine *models* (DMI vendor/product, the device-tree model)
   are kept: millions of units share them. Fixture tests assert that serials and paths never appear.
5. **Usable, not just present.** For each compute API, `present` = the library/tool exists; `usable` = it loads (or
   its tool ran) **and** at least one device is reachable by the node's own (unprivileged) user.

## Document

```json
{
  "probeVersion": 1,
  "agent": {"name": "aigw-node-linux", "version": "0.1.0"},
  "takenAt": "2026-11-18T15:00Z",
  "os": {"family": "linux", "kernel": "6.8.0-49-generic", "kernelVersion": "6.8.0", "distroId": "ubuntu",
         "distroVersionId": "24.04", "distroName": "Ubuntu 24.04.1 LTS", "arch": "x86_64", "libc": "glibc 2.39"},
  "device": {"vendor": "LENOVO", "product": "ThinkPad X1 Carbon Gen 11", "board": "21HM004GUS", "chassis": "laptop"},
  "cpu": {"arch": "x86_64", "vendor": "GenuineIntel", "model": "12th Gen Intel(R) Core(TM) i7-1265U", "sockets": 1,
          "cores": 10, "threads": 12, "minMHz": 400, "maxMHz": 4800,
          "clusters": [{"model": "…", "threads": 4, "maxMHz": 4800, "type": "performance"},
                       {"model": "…", "threads": 8, "maxMHz": 3600, "type": "efficiency"}],
          "cacheKB": {"l1d": 352, "l2": 6656, "l3": 12288},
          "isa": ["sse4.2", "avx", "avx2", "fma", "f16c", "avx-vnni"], "governor": "powersave"},
  "memory": {"totalMB": 15668, "availableMB": 9645, "swapTotalMB": 8191, "swapFreeMB": 8191, "cgroupLimitMB": 1536},
  "storage": {"dataDirFreeMB": 51200, "dataDirTotalMB": 204800, "fsType": "btrfs"},
  "gpus": [{"vendor": "intel", "vendorId": "0x8086", "deviceId": "0x46a6", "name": "Alder Lake-UP3 GT2 [Iris Xe Graphics]",
            "driver": "i915", "kind": "integrated", "renderNode": true, "accessible": true}],
  "npus": [{"driver": "intel_vpu", "vendorId": "0x8086", "deviceId": "0x7d1d", "accessible": false}],
  "compute": {
    "tflite":   {"usable": true, "present": true, "version": "2.14.1", "via": "dlopen libtensorflow-lite.so.2.14.1",
                 "devices": [{"name": "CPU (XNNPACK)", "type": "cpu"}]},
    "vulkan":   {"usable": true, "present": true, "version": "1.3.275", "via": "vulkaninfo",
                 "devices": [{"name": "Intel(R) Graphics (ADL GT2)", "type": "integrated-gpu", "apiVersion": "1.3.274"}]},
    "opencl":   {"usable": true, "present": true, "via": "icd", "devices": [{"name": "intel", "type": "icd"}]},
    "cuda":     {"usable": false, "present": false},
    "rocm":     {"usable": false, "present": false},
    "openvino": {"usable": false, "present": false, "notes": "an Intel NPU is present but OpenVINO is not installed"}
  },
  "power": {"source": "battery", "batteryPresent": true, "batteryPercent": 64, "profile": "balanced"},
  "thermal": {"maxTempC": 52.5, "zones": [{"type": "acpitz", "tempC": 41}, {"type": "x86_pkg_temp", "tempC": 52.5}]},
  "bench": {"budgetSec": 30, "elapsedSec": 30.04, "threads": 10,
            "goFp32MatmulGflops1T": 6.3, "goFp32MatmulGflops": 25.1, "goInt8MatmulGops1T": 6.2, "goInt8MatmulGops": 24.4,
            "memCopyGBps": 96, "memCopyGBpsMT": 116.7,
            "runtimes": [{"backend": "xnnpack-cpu", "runtime": "tflite 2.14.1", "threads": 4,
                          "fp32MatmulGflops": 186.6, "int8MatmulGops": 717.1, "refModel": "aigw-ref-cnn-v1",
                          "refModelLoadMs": 3.3, "refModelP50Ms": 2, "refModelP95Ms": 2.2, "refModelRuns": 243}]},
  "warnings": []
}
```

## Fields

### Top level

| Field | Type | Meaning |
|---|---|---|
| `probeVersion` | int | `1` |
| `agent.name`, `agent.version` | string | producer (`aigw-node-linux`, later `aigw-android`) |
| `takenAt` | string | UTC, **truncated to the hour**, `YYYY-MM-DDTHH:00Z` |
| `warnings` | string[] | parts that could not be probed (optional) |

### `os`

| Field | Meaning |
|---|---|
| `family` | `linux` (Android: `android`, macOS: `macos`) |
| `kernel` | `uname -r` |
| `kernelVersion` | numeric prefix of `kernel` (`6.8.0`); what recipe `os: {linux: …}` constraints compare |
| `distroId`, `distroVersionId`, `distroName` | `/etc/os-release` `ID`, `VERSION_ID`, `PRETTY_NAME` |
| `arch` | `uname -m`: `x86_64`, `aarch64`, `armv7l`, `riscv64` |
| `libc` | `glibc 2.39` (`getconf GNU_LIBC_VERSION`) or `musl` |
| `container` | `docker`, `podman`, `lxc`, … when inside one (`systemd-detect-virt -c`, `/.dockerenv`, …) |
| `virtualization` | `kvm`, `qemu`, `vmware`, `microsoft`, `wsl`, `amazon`, … when a VM (`systemd-detect-virt -v`, DMI) |

### `device`

The machine *model*: DMI on PCs, the device tree on ARM boards. Placeholder DMI strings ("To Be Filled By O.E.M.",
"Default string", …) are dropped.

| Field | Meaning |
|---|---|
| `vendor` | DMI `sys_vendor`; ARM: from the device-tree model (`Raspberry Pi`) |
| `product` | DMI `product_name` (Lenovo: `product_version`, the readable name), else `product_family`; ARM: device-tree `model` |
| `board` | DMI `board_name` |
| `chassis` | `laptop` \| `desktop` \| `server` \| `tablet` \| `embedded` \| `other` (SMBIOS chassis type; ARM boards: `embedded`); Android: `phone` \| `tablet` \| `tv` |
| `soc` | ARM: the last (most generic) device-tree `compatible` entry, e.g. `brcm,bcm2712` |

### `cpu`

| Field | Meaning |
|---|---|
| `arch` | as `os.arch` |
| `vendor` | x86 `vendor_id` (`GenuineIntel`, `AuthenticAMD`); ARM implementer (`ARM`, `Qualcomm`, `Apple`, …) |
| `model` | x86 `model name`; ARM: core name from implementer + part (`Cortex-A76`), else `lscpu`, else `<vendor> part 0x…` |
| `sockets`, `cores`, `threads` | packages, physical cores, online logical CPUs (sysfs topology, else `/proc/cpuinfo`) |
| `minMHz`, `maxMHz` | lowest `cpuinfo_min_freq` / highest `cpuinfo_max_freq` (absent in most VMs) |
| `clusters[]` | groups of identical cores, fastest first: `model`, `threads`, `maxMHz`, `type` (`performance` / `efficiency` from the kernel's hybrid PMUs `cpu_core` / `cpu_atom`) |
| `cacheKB` | `l1d`, `l2`, `l3`: sums over the distinct cache instances |
| `isa[]` | AI-relevant extensions every core has, fixed vocabulary below |
| `governor` | cpufreq governor of cpu0 |

**ISA vocabulary.** Only these names appear, in this order:

| arch | names (Linux source flag) |
|---|---|
| x86 | `sse4.2` (`sse4_2`), `avx`, `avx2`, `fma`, `f16c`, `avx-vnni` (`avx_vnni`), `avx-vnni-int8`, `avx-ifma`, `avx512f`, `avx512bw`, `avx512dq`, `avx512vl`, `avx512cd`, `avx512vbmi`, `avx512-vnni` (`avx512_vnni`), `avx512-bf16`, `avx512-fp16`, `avx10`, `amx-tile`, `amx-int8`, `amx-bf16`, `amx-fp16` |
| ARM | `neon` (`asimd`, armv7 `neon`), `fp16` (`asimdhp`: half-precision SIMD arithmetic), `dotprod` (`asimddp`), `i8mm`, `bf16`, `fhm` (`asimdfhm`), `sve`, `sve2`, `sme`, `sme2` |

What they mean for inference: `avx2`+`fma` is XNNPACK's fast fp32 path on x86; `avx-vnni` / `avx512-vnni` speed up
int8 dot products; `amx-*` are Sapphire Rapids+ matrix units; on ARM `dotprod` and `i8mm` speed up int8, `fp16`
enables fp16 inference, `sve`/`sme` wider vectors and matrix units.

### `memory`, `storage`

| Field | Meaning |
|---|---|
| `memory.totalMB`, `availableMB` | `MemTotal`, `MemAvailable` (what can be allocated without swapping) |
| `memory.swapTotalMB`, `swapFreeMB` | swap |
| `memory.cgroupLimitMB` | the tightest `memory.max` from the node's cgroup up (systemd `MemoryMax=`, a container limit) |
| `storage.dataDirFreeMB`, `dataDirTotalMB` | space on the file system that holds the node's data directory (models are stored there) |
| `storage.fsType` | its type (`ext4`, `btrfs`, `overlay`, …) |

### `gpus[]`, `npus[]`

GPUs are the DRM devices with a render node (`/sys/class/drm/card*` whose device has a `renderD*`; display-only
controllers such as the Pi's `vc4` or `simpledrm` are skipped). NPUs are the DRM accel devices
(`/sys/class/accel/accel*`, e.g. Intel `intel_vpu`, AMD `amdxdna`, Rockchip `rocket`).

| Field | Meaning |
|---|---|
| `vendor` | `intel` \| `amd` \| `nvidia` \| `arm` \| `qualcomm` \| `broadcom` \| `apple` \| `imagination` \| `vivante` \| `virtio` \| `other` |
| `vendorId`, `deviceId` | PCI ids (`0x8086`, `0x46a6`) when on PCI |
| `name` | `lspci -mm -nn` device name, else the device-tree compatible, else the driver |
| `driver` | kernel driver (`i915`, `xe`, `amdgpu`, `nvidia`, `v3d`, `panfrost`, …) |
| `cores` | GPU core count when the system reports it (Apple silicon) |
| `unifiedMemory` | `true` when the GPU shares system RAM instead of dedicated VRAM (Apple silicon) |
| `metalFamily` | macOS: the Metal GPU family (`metal4`) |
| `kind` | `integrated` (PCI root bus 00, or an SoC GPU) \| `discrete` \| `unknown` |
| `vramMB` | dedicated memory when the driver reports it (amdgpu) |
| `renderNode` / `accessible` | a render node exists / this user can open it read-write (membership of `render`/`video`) |

### `compute`

Each of `tflite`, `vulkan`, `opencl`, `cuda`, `rocm`, `openvino` (and `metal` on macOS, omitted elsewhere) is an object:
`{usable, present, version?, via?, devices?[{name, type?, apiVersion?, memoryMB?, compute?}], notes?}`.

| API | How it is detected (no root, nothing installed) |
|---|---|
| `tflite` | the node's runtime: `dlopen` of the TFLite C library; `devices` = `CPU (XNNPACK)` when XNNPACK is compiled in |
| `vulkan` | `vulkaninfo --summary` (devices, API versions; `usable` needs a non-CPU device), else `libvulkan.so.1` + ICD files + an accessible render node (`via: libvulkan`) |
| `opencl` | `clinfo -l`, else ICD files in `/etc/OpenCL/vendors` (usable with an accessible GPU, or `pocl`) |
| `cuda` | `nvidia-smi --query-gpu=name,memory.total,driver_version,compute_cap` (`compute` = capability `8.6`), else `libcuda.so` / `/dev/nvidiactl` |
| `rocm` | `/dev/kfd` (usable when accessible), `rocminfo` agents (`compute` = `gfx1103`), `/opt/rocm/.info/version` |
| `openvino` | `libopenvino.so*`; devices `CPU`, `GPU` (an accessible Intel GPU), `NPU` (an accessible `intel_vpu`) |

`devices[].type`: `integrated-gpu`, `discrete-gpu`, `virtual-gpu`, `cpu`, `npu`, `gpu`, `icd` (only an ICD file
was seen), `other`.

### `power`, `thermal`

| Field | Meaning |
|---|---|
| `power.source` | `ac` (a mains/USB supply online, or a battery charging/full without one) \| `battery` \| `unknown` (no supply reported: most desktops, servers, boards and VMs) |
| `power.batteryPresent`, `batteryPercent` | system batteries only (peripheral batteries with `scope=Device` are ignored); percent averaged over batteries |
| `power.profile` | ACPI `platform_profile` (`low-power`, `balanced`, `performance`) |
| `thermal.zones[]` | `/sys/class/thermal/thermal_zone*`: `type`, `tempC` (0.1 °C; implausible values dropped) |
| `thermal.maxTempC` | hottest zone |

### macOS

On macOS (`probe.Env.GOOS == "darwin"`) the same document is filled from short helper-tool runs (`sysctl`,
`sw_vers`, `vm_stat`, `pmset`, `system_profiler`), with no cgo and no extra dependencies. Fields are the ones above
unless listed here; what a Mac cannot tell without privileges stays absent.

| Section | Source |
|---|---|
| `os` | `family: macos`, `distroId: macos`, `distroVersionId` = `sw_vers -productVersion`, `distroName` = `macOS <version>`; `kernel` / `kernelVersion` = Darwin `kern.osrelease` (`25.6.0`); `arch` = `hw.machine` (`arm64`, `x86_64`); `virtualization: apple` when `kern.hv_vmm_present` is 1 |
| `device` | `vendor: Apple`; `product` = `system_profiler SPHardwareDataType` model name (`MacBook Pro`); `board` = `hw.model` (`Mac15,6`); `chassis` `laptop` / `desktop` from the model name; `soc` = chip (`Apple M3 Pro`, Apple silicon only) |
| `cpu` | `model` = `machdep.cpu.brand_string`; `cores` / `threads` = `hw.physicalcpu` / `hw.logicalcpu`; `clusters[]` from `hw.perflevel0/1` (`performance` / `efficiency`, `threads`); no frequencies or cache sizes; `isa[]` from `hw.optional.arm.*` (`AdvSIMD` = `neon`, `FEAT_FP16`, `FEAT_DotProd`, `FEAT_I8MM`, `FEAT_BF16`, `FEAT_FHM`, `FEAT_SME`, `FEAT_SME2`) or, on Intel, `machdep.cpu.features` / `leaf7_features` (same x86 vocabulary, AVX-512 subset) |
| `memory` | `totalMB` = `hw.memsize`; `availableMB` = (free + inactive + speculative pages) × page size from `vm_stat`; swap from `vm.swapusage` |
| `storage` | free/total of the data directory's volume (`statfs`); `fsType` is not reported |
| `gpus[]` | `system_profiler SPDisplaysDataType`: `vendor`, `name`, `cores`, `metalFamily`; Apple GPUs are `integrated` with `unifiedMemory: true`; discrete AMD GPUs report `vramMB` |
| `compute.metal` | `usable` when a GPU is listed (`via: system_profiler`, `version` = the Metal family) |
| `power` | `pmset -g batt`: `source` `ac` / `battery`, `batteryPresent`, `batteryPercent` (no `profile`) |
| `thermal` | empty (no unprivileged temperature source) |

`system_profiler` output also holds the serial number, the hardware UUID, the provisioning UDID and the names of
attached monitors. The probe decodes only the fields in the table, never stores or logs the raw output, and the
battery id from `pmset` is dropped, so rule 4 holds. `kinherd-node probe --facts` on an Apple-silicon laptop gives
`manufacturer: Apple`, `model: MacBook Pro`, `soc: Apple M3 Pro`, `os: macOS 26.6.1`, `ramMB: 36864`, `abi: [arm64]`.

### `bench` (optional)

Present when the micro-benchmarks ran (`kinherd-node probe --bench 30s`, default; `--bench 0` skips them). The suite
stays within `budgetSec` (default 30 s): about 40 % for the portable Go kernels, the rest for the runtime.

| Field | Meaning |
|---|---|
| `budgetSec`, `elapsedSec` | configured budget and actual duration |
| `threads` | goroutines of the multi-threaded Go runs (physical cores) |
| `goFp32MatmulGflops1T`, `goFp32MatmulGflops` | 192×192 fp32 matmul in plain Go, 1 thread / `threads`: a portable floor (scalar code), comparable across devices, **not** a SIMD measurement |
| `goInt8MatmulGops1T`, `goInt8MatmulGops` | the same with int8 × int8 → int32 |
| `memCopyGBps`, `memCopyGBpsMT` | `copy()` of 64 MiB, bytes read + written (STREAM "copy" convention), 1 thread / `threads` |
| `runtimes[]` | one entry per inference backend the node can use: |
| `runtimes[].backend`, `runtime`, `threads` | e.g. `xnnpack-cpu`, `tflite 2.14.1`, the interpreter threads the node serves with |
| `runtimes[].fp32MatmulGflops` | one TFLite `FULLY_CONNECTED` [64×1024]·[1024×1024]ᵀ fp32, invoked repeatedly |
| `runtimes[].int8MatmulGops` | the same fully int8-quantised (symmetric int8 weights, int32 bias) |
| `runtimes[].refModel` | `aigw-ref-cnn-v1`: a MobileNet-v1-style fp32 CNN, 224×224×3 input, ≈0.3 GFLOP (conv3×3/2 → 4 depthwise-separable blocks → avgpool → FC 10) |
| `runtimes[].refModelLoadMs` | model load + first (warm-up) invoke |
| `runtimes[].refModelP50Ms`, `refModelP95Ms`, `refModelRuns` | nearest-rank percentiles of the invoke latency (0.1 ms) over the runs that fit the slot |
| `runtimes[].error` | what failed, if anything |
| `skipped[]` | parts that did not run (`runtimes: no inference runtime …`) |

The reference models are **generated** by the node (`node-linux/internal/runtime/refmodel.go`: TFLite flatbuffers
with deterministic weights), not downloaded, so every node runs byte-identical models and the numbers compare
across devices. A change to them gets a new name (`aigw-ref-cnn-v2`).

## Hello device facts

The probe also yields the `hello` `device` object recipes match on ([RECIPES.md](RECIPES.md)):

| `device` field | From the probe (Linux) |
|---|---|
| `manufacturer` | `device.vendor`, else `Generic` |
| `model` | `device.product`, else `Linux <arch>` (+ ` (docker)` / ` (kvm)`) |
| `soc` | `device.soc` + ` (<cpu.model>)` on ARM boards, else `cpu.model` (so `soc: [i7-1265U]` or `[bcm2712]` match) |
| `os` | `Linux <kernelVersion> (<distroName>)`: the family is `linux` |
| `osVersion` | `os.kernelVersion` (`os: {linux: ">=6.1"}` compares the kernel) |
| `abi` | `[<os.arch>, <Debian arch>]`, e.g. `["aarch64", "arm64"]`, `["x86_64", "amd64"]` |
| `ramMB`, `cpus` | `memory.totalMB`, `cpu.threads` |
| `accelerators` | the node runtime's: `["cpu"]` today |
| `diskReadMBps` | `kinherd-node run` only: the sequential read speed (MB/s) of the slowest volume with a chat model file, at most 256 MB or 3 s per volume, no writes; absent without chat models |

`kinherd-node probe --facts` prints it.

## Android

Implemented in `app/src/main/java/dev/kinherd/app/probe` (flavor backends in `app/src/{litert2,nnapi}/…/probe/BenchBackends.java`;
reference models exported byte-identical into `app/src/main/assets/refmodels` by `TestExportRefModels` in node-linux).
The bench (≤ 20 s, low priority) runs only on a charger or a TV with ≥ 350 MB free, is cached a day or until the app
is updated, and a fresh probe re-sends `hello`. NNAPI devices are found by trying known vendor names. The Android node fills the same document: `os.family: "android"`, `os.kernel` from `uname`, `distroId: "android"`,
`distroVersionId` = `Build.VERSION.RELEASE`, `device.vendor`/`product` = `Build.MANUFACTURER`/`MODEL`, `device.soc` =
`Build.SOC_MODEL`; CPU from `/proc/cpuinfo` and sysfs exactly as here (same ISA vocabulary); `compute.tflite` =
LiteRT (`devices`: CPU, GPU, NPU as the flavor allows), `compute.vulkan`/`opencl` from the system libraries,
`nnapi` may be added as another API key; `power` from `BatteryManager`, `thermal` from `PowerManager`
thermal status; `bench.runtimes[]` one entry per LiteRT backend (`litert-gpu`, `litert-cpu`,
`interpreter-xnnpack`, `nnapi:<accelerator>`) running the same generated reference models.

## Hub

The hub (server/, `internal/probe`, `internal/estimate`, `internal/server/probes.go`) keeps the **latest probe per
node**: a newer `hello` replaces it, revoking the node's key deletes it. Before anything is stored or used it is
parsed again, as defense in depth:

- at most 64 KB, `probeVersion` 1 only (another version is logged and ignored; the node still connects);
- decoded into the schema above, so every field the schema does not have is dropped;
- strings bounded and printable; enumerated fields (`os.family`, `device.chassis`, GPU `vendor`/`kind`,
  `power.source`, API device `type`, …) kept only with a known value; `cpu.isa` filtered to the vocabulary; PCI ids
  must look like `0x8086`; numbers clamped to sane ranges;
- `takenAt` truncated to the hour again; the hub's own receive time is stored truncated to the hour too;
- free text (`via`, `notes`, `warnings`, `skipped`, runtime `error`) keeps only the last element of any file path
  (`/home/alice/lib/libtflite.so` → `libtflite.so`);
- any string that looks like a MAC, IPv4/IPv6 address, e-mail address, UUID, a 16+ digit hex id or a 12+ character
  letter-and-digit serial is dropped.

Who may read a stored probe (`GET /v1/nodes/{name}/probe`): the admin, the node's own key and the client keys of
the node's owner; any other key gets 404. See [SERVER.md](SERVER.md), *Device probes and estimates*.

### Registry aggregate

`GET /public/v1/registry/probes` (and `/v1/registry/probes`) groups the stored probes by device class
(`device.vendor`, `device.product`, `cpu.model`, `os.distroId`) and publishes, per class, the node count, the
majority `arch`, `chassis` and ISA extensions, and medians of `memory.totalMB`, `cpu.threads`,
`bench.memCopyGBpsMT` and, per runtime backend, `refModelP50Ms`, `fp32MatmulGflops` and `int8MatmulGops`. Never
per node: no node names, owners or times.

- **k-anonymity:** a class is published only with probes from at least `public.probeMinNodes` (3) distinct nodes
  belonging to at least `public.probeMinOwners` (2) owners, received within `public.probeMaxAgeDays` (90); each
  median only when at least that many nodes reported it (a backend only when that many nodes benchmarked it).
- **Excluded:** containers and VMs (`os.container` / `os.virtualization` set): their figures describe a slice of a
  host. Also nodes still pending approval and revoked keys.

### Public benchmark registry

"What can my device run?" (`internal/benchreg`, `internal/server/registry_public.go`). Every paired, approved
node of any owner files its benchmark frames (and `POST /v1/registry/results` with its node key) in the registry,
tagged with its owner, its node key and how it arrived (`via`: `frame`, `api`, `seed`). An automatic result
replaces the same node's earlier result for the same model, version and backend; manual results of the admin key
are always added and belong to the operator. A node with a stored probe cannot pick its device: manufacturer,
model and SoC come from the probe's fingerprint, whatever its hello or its submission says. Results filed before
owners were recorded are attributed to the node key of that name that was live when they were filed; a result no
key matches is unattributed and never counts.

What is public, and where:

| Path | Content |
|---|---|
| `/public/registry` | HTML, "pick your device": device classes with public results (`?q=` filters), models |
| `/public/registry/devices/{slug}` | one device class: per model and backend the verdict, latency, owner bucket, week (exact figures from 2k owners) |
| `/public/registry/models/{id}` | one model: the device classes that run it, same columns |
| `/public/v1/registry/index`, `/devices/{slug}`, `/models/{id}` | the same as JSON |

- **Cells:** a device class is manufacturer + model + SoC (the OS version is ignored); a cell is class × model ×
  backend (lower-cased). A cell is public only with results from at least `public.registryMinOwners` (k, 5)
  distinct **registry-trusted** owners: the operator (admin key, seed, the operator's own nodes, counted as
  **one** owner), and owners the operator has flagged *registry-trusted* on `/admin/registry` (audited in the
  moderation log, the audit log and the account events log) that are also at least 14 days old, not a disabled
  account, and whose submitting node key has been active for at least 7 days. Owners without an account
  (created with `/v1/admin/owners`) need the flag too. Ages alone only delay a Sybil attack, so the flag is
  required. Results of other owners are not aggregated at all (a burst of accounts neither makes a cell public
  nor moves its figures). Results filed before an owner was flagged count once it is; unflagging takes effect at
  the next build. Seed and curated results follow the same rule. A withheld class or model
  answers 404 like an unknown one, and the number of withheld cells is not published.
- **Robust figures:** each node counts once per cell (its newest result; versions do not multiply), each owner's
  nodes are reduced to that owner's median p50/p95 and majority verdict, and the cell takes the median and the
  majority across owners. Failures carry no latency.
- **Published per cell:** the verdict, the owner count as a bucket (`5-9`, `10-49`, `50+`), the curated tweak
  text, and when its newest result was filed: the `month` (`2026-11`). Only with at least **2k** trusted owners
  (`detailed`) the `week` (its Monday) instead, the exact medians, the owners per verdict and the model versions;
  below that the latencies are ranges
  (`<10 ms`, `10-30 ms`, `30-100 ms`, `100-300 ms`, `300 ms-1 s`, `>1 s`) and there are no counts or versions.
  The class name is derived from manufacturer and model, never from a submitted display name.
- **Never published:** node names, key names, owners or owner ids, IP addresses, probe documents, exact
  timestamps (days on the legacy list, weeks in the aggregates), and free text of submitters. The only free text
  in a cell is the curated tweak text of the operator's manual results.
- **Individual results** stay private to their owner: `GET /public/v1/registry` (the per-result list the website
  used first) shows the operator's results only, `GET /v1/registry` shows a non-admin key the operator's results
  and its own owner's, and the estimator compares a device only with those.
- **Devices:** `/public/v1/registry/devices` lists only device rows the seed or the operator filed (`provenance`),
  one per class with class-level fields (slug, name, manufacturer, model, SoC). A node's submission never sets or
  changes a device's display name or notes. A recipe status files its node's device as an operator row only when
  the node is the operator's; an account's node files a node row (rows filed as operator rows by accounts' recipe
  statuses before are turned back into node rows once). `/public/v1/registry/recipes` counts every node but lists
  only seed and operator device rows as verified devices.
- **Model and device lists:** `GET /v1/registry/models` and `/v1/registry/devices` are scoped like
  `GET /v1/registry`: the admin key sees every row; any other key the seed's and the operator's rows plus the
  rows its own owner's results (and, for devices, recipe statuses) reference. A model version or device row only
  another owner filed is never listed, not even its id. The operator's own keys also see rows no result references
  and unattributed rows, so a hub without accounts lists what it always did. `/public/v1/registry/models` lists
  the seed's catalogue and the operator's model versions only; other owners' models appear publicly only as
  k-anonymous cells (`/public/v1/registry/index`, `/public/registry`).
- **Load:** the built registry is memoized for 60 s, one build at a time. Submissions do not invalidate it (a
  node key cannot keep it empty); new results appear within the TTL. While an expired registry is rebuilt,
  readers get the previous one. Moderation and trust changes invalidate it at once.
- **Pages:** server-rendered, no JavaScript, `Content-Security-Policy: default-src 'none'; style-src 'self';
  form-action 'self'; frame-ancestors 'none'`, one stylesheet; `Cache-Control: public, max-age=300` and an `ETag`
  like the JSON; the `registryPerMinute` rate limit.
- **Moderation** (`/admin/registry`): flag or unflag owners as registry-trusted, hide or unhide a result, exclude or include every submission of a node
  (kept, never aggregated or public, including later submissions; a hidden result stays hidden when its node
  resubmits), and outlier flags (p50 more than 3× or less than ⅓ of its cell's median, cells of at least 3 timed
  results). Every action is logged in the moderation log on that page and in the audit log (method `MODERATE`).

## Estimates

`GET /v1/nodes/{name}/estimate`, the dashboard's node page and the unauthenticated, rate-limited
`POST /v1/estimate` ("check my device": post a probe, nothing is stored) answer, for **every model in the
catalogue** (the registry's models with their seeded metadata, the package store's signed manifests, and the
node's own models). The registry's part is scoped like `/v1/registry/models`: for a node, the seed's, the
operator's and the node's owner's model versions; for the anonymous `POST /v1/estimate`, the public list (the
seed's and the operator's):

```json
{"model": "clip-l14-336", "version": "1", "verdict": "runs-slowly", "confidence": "medium",
 "reasons": ["≈3.8 s per request on xnnpack-cpu (probe), over 1.0 s", "fp16 weights expand to fp32 on the CPU: ~1164 MB"],
 "backend": "xnnpack-cpu", "p50ms": 3816.5, "source": "probe",
 "memory": {"needMB": 1209, "availableMB": 6938, "basis": "probe"},
 "backends": [{"backend": "xnnpack-cpu", "class": "cpu", "p50ms": 3816.5, "source": "probe"}],
 "price": {"price": 0.057354, "low": 0.028677, "high": 0.114708, "latencySource": "estimate", "class": "cpu", "explanation": "3.82 s p50 (estimate) on cpu × 1.5 → …"}}
```

**Verdicts**, checked in this order:

| Verdict | When |
|---|---|
| `unsupported` | the model needs another runtime than LiteRT/TFLite, or the probe says `compute.tflite.usable: false` (Linux); no backend of the device is in the package's `accelerators` or allowed by `compute.delegates`; or every backend failed in a benchmark |
| `wont-fit` | RAM: need > available, where need = max(`memoryMB`, `compute.weightsMB` × 2 for fp16 weights on a CPU-only device) + `compute.peakActivationMB`, and available = `memory.availableMB` bounded by `cgroupLimitMB` (no probe: 40 % of hello `ramMB`, low confidence); disk: 1.1 × the package size > `storage.dataDirFreeMB` (not for installed models); or a benchmark ran out of memory |
| `runs-slowly` | the best backend's p50 per request is over 1 s |
| `runs` | otherwise (also when nothing predicts a latency: then `confidence: low` and the reason says so) |

**Latency per backend**, the first source that has a number (`source`):

1. `benchmark`: this node's own `benchmark` frame for the model on that backend (`confidence: high`). Real data
   always wins; a `fails` there marks the backend failed.
2. `registry`: the registry's result for the model on the same device manufacturer and model (`medium`).
3. `reference`: the manifest's `compute.reference` when it names this device (`medium`).
4. `probe+calibrated` / `probe`: from the probe's runtime micro-benchmarks (`medium`). Throughput = the reference
   model's 0.2985 GFLOP / `refModelP50Ms` for CNNs, or 0.6 × `fp32MatmulGflops` when the model is matmul-bound
   (`ops` starts with `FULLY_CONNECTED` / `BATCH_MATMUL`); × `int8MatmulGops / fp32MatmulGflops` (clamped 1–3) for
   int8 weights. p50 = `gflopsPerInvoke` / throughput, at least the time to read the weights once at
   `memCopyGBpsMT`, × `invokesPerRequest`. When the node has its own benchmarks of other models with metadata,
   the median measured / predicted ratio of that backend class (clamped 0.25–4) is applied: `probe+calibrated`.
5. `scaled-benchmark`: another model's benchmark on the same backend class (this node or the same device model),
   scaled by the two models' operations per request and ×/÷ 2 between integer and float weights (`low`).

The **price** is the suggestion of the credits module for the predicted p50 and device class (`latencySource:
"estimate"`, or `"registry"` when measured), against the other listings of the model. It is in the answer only on a hub
where the owners of devices set prices, the older mode of the credits module ([CREDITS.md](CREDITS.md)); without the
module, and with a price table, estimates name no price.

**Without a probe** (today's Android nodes) the estimate uses the hello facts (`ramMB`, `accelerators`) and the
benchmarks only: `basis: "hello"`, overall `confidence: "low"`. **In a container or VM** the estimate still works
and says so in `notes`.

Sample (`node-linux/test/sample-probe-docker-arm64.json`, Docker on Apple silicon, XNNPACK 4 threads: 271 GFLOP/s
on the reference CNN, 335 GFLOP/s fp32 / 938 GOP/s int8 FC):

| Model | Verdict | p50 / request | Memory need |
|---|---|---|---|
| mobilenet-v2-int8 | runs | 0.8 ms | 43 MB |
| efficientnet-lite0-int8 | runs | 1.1 ms | 32 MB |
| efficientnet-lite2-int8 | runs | 2.1 ms | 43 MB |
| mobilenet-v2-fp32 | runs | 2.2 ms | 70 MB |
| efficientnet-lite4-int8 | runs | 6.7 ms | 64 MB |
| clip-vit-b16 | runs | 350 ms | 408 MB |
| clip-l14-336 | runs-slowly | 3.8 s | 1209 MB (fp16 → fp32 on CPU) |

A Raspberry Pi 5 (31 GFLOP/s reference CNN, 52 GFLOP/s FC) gets EfficientNet-Lite4 int8 ≈ 62 ms (`runs`) and CLIP
L/14 ≈ 27 s (`runs-slowly`). Expect ±2× from the probe alone; the node's first benchmarks calibrate the rest.

### What the Android probe must send

For estimates as good as the Linux node's, the Android node's probe needs, beyond the schema above:

- `memory.availableMB` from `ActivityManager.MemoryInfo.availMem` (and `totalMB` from `totalMem`): the wont-fit
  check is only as good as this number; today the hub assumes 40 % of hello `ramMB`;
- `storage.dataDirFreeMB` of the app's files directory (packages install there);
- `bench.runtimes[]`, one entry **per LiteRT backend** (`litert-gpu`, `litert-cpu`, `interpreter-xnnpack`,
  `nnapi:<accelerator>`), each running the generated `aigw-ref-cnn-v1` (`refModelP50Ms`) and the FC matmuls
  (`fp32MatmulGflops`, `int8MatmulGops`); a backend that cannot load a graph sets `error`. These names must equal
  the `backend` the node reports in `benchmark` frames so calibration matches them;
- `compute.nnapi` (`usable`, `devices[]` = the NNAPI device names) and `compute.tflite.devices` with the GPU/NPU
  the build flavor can reach;
- `bench.memCopyGBpsMT` (bandwidth floor of large models);
- `device.chassis`: `phone`, `tablet` or `tv` (accepted by the hub) so the registry groups device classes sensibly.

The reference models must be byte-identical to the Linux node's (`refmodel.go`) so numbers compare across nodes.
