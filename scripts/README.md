# Host networking helpers

KumaBox's default TAP/eBPF networking needs `/sys/fs/bpf`, IPv4 forwarding, and
shared host-level FORWARD/MASQUERADE rules; the optional direct-bridge mode
needs a Linux bridge and (by default) DHCP. These scripts make both paths
reproducible.

## `kumabox-check.sh`

```bash
sudo kumabox-check.sh              # read-only checks
sudo kumabox-check.sh --fix        # fix dirs/sysctl/bpf/eBPF NAT rules
sudo kumabox-check.sh --upgrade    # also install/upgrade Cloud Hypervisor
```

`--fix` creates managed directories, enables IPv4 forwarding, mounts
`/sys/fs/bpf` if needed, and runs `kumabox-ebpf setup` to install the shared
host-level forwarding and `--random-fully` MASQUERADE rules for the eBPF subnet
(default `10.89.0.0/16`, TAP prefix `kt`).

## `kumabox-ebpf.sh`

```bash
sudo kumabox-ebpf.sh setup [SUBNET] [TAP_PREFIX]   # default: 10.89.0.0/16 kt
sudo kumabox-ebpf.sh check [SUBNET] [TAP_PREFIX]
sudo kumabox-ebpf.sh remove [SUBNET] [TAP_PREFIX]
```

Per-sandbox address translation and isolation run in TC eBPF programs attached
directly to host TAP devices (no per-sandbox netns, veth, or firewall rules).
IPAM leases are stored atomically in KumaBox's SQLite WAL metadata database.

## `kumabox-bridge.sh`

```bash
# DHCP (default, matches Cocoon's bridge mode)
sudo kumabox-bridge.sh create kubebr0 10.99.0.0/16

# Static IPAM (no DHCP server)
sudo kumabox-bridge.sh create kubebr0 10.99.0.0/16 --static

sudo kumabox-bridge.sh delete kubebr0
```

The DHCP path installs and starts
`kumabox-bridge-dhcp@<bridge>.service` (environment in
`/etc/kumabox/bridge-<bridge>.env`) so dnsmasq survives a reboot. The script
does not persist the bridge device itself; use systemd-networkd or your normal
network configuration for that.

Then create a sandbox with:

```bash
sudo kumabox run IMAGE --bridge kubebr0 --nics 1
# or, without a DHCP server:
sudo kumabox run IMAGE --bridge kubebr0 --bridge-static --nics 1
```

Bridge TAPs are named `bt<id8>-<index>`. DHCP is the default; `--bridge-static`
uses KumaBox's deterministic lease directory under
`/var/lib/kumabox/network/bridge/<bridge>/`.

## Live resize

Both TAP/eBPF and bridge modes support:

```bash
sudo kumabox net SANDBOX --nics N
```

DHCP bridge resize relies on the guest's `systemd-networkd`; `--wait-network`
uses the current guest agent's DHCP reconfiguration path.
