#!/usr/bin/env bash
# scripts/kumabox-check.sh — Pre-flight check and repair tool for KumaBox.
#
# Usage:
#   ./scripts/kumabox-check.sh              # Check only
#   ./scripts/kumabox-check.sh --fix        # Check and fix issues
#   ./scripts/kumabox-check.sh --upgrade    # Check, fix, and upgrade dependencies

set -uo pipefail

# sudo commonly supplies a restricted PATH without the sbin directories that
# contain sysctl, modprobe, iptables and mkfs.ext4 on Ubuntu.
PATH="${PATH:-}:/usr/local/sbin:/usr/sbin:/sbin"
export PATH

# ---------------------------------------------------------------------------
# Configuration (override via environment)
# ---------------------------------------------------------------------------
KUMABOX_ROOT_DIR="${KUMABOX_ROOT_DIR:-/var/lib/kumabox}"
KUMABOX_RUN_DIR="${KUMABOX_RUN_DIR:-/run/kumabox}"
KUMABOX_LOG_DIR="${KUMABOX_LOG_DIR:-/var/log/kumabox}"
KUMABOX_EBPF_SUBNET="${KUMABOX_EBPF_SUBNET:-10.89.0.0/16}"
KUMABOX_EBPF_PREFIX="${KUMABOX_EBPF_PREFIX:-kt}"

# Dependency versions
CH_VERSION="${CH_VERSION:-v55.0}"

# Architecture detection
ARCH=$(uname -m)
case "$ARCH" in
    x86_64)  CH_SUFFIX="" ;;
    aarch64) CH_SUFFIX="-aarch64" ;;
    *) echo "Unsupported architecture: $ARCH"; exit 1 ;;
esac

# ---------------------------------------------------------------------------
# Flags
# ---------------------------------------------------------------------------
FIX=false
UPGRADE=false
for arg in "$@"; do
    case "$arg" in
        --fix)     FIX=true ;;
        --upgrade) FIX=true; UPGRADE=true ;;
        --subnet=*) KUMABOX_EBPF_SUBNET="${arg#--subnet=}" ;;
        -h|--help)
            cat <<EOF
Usage: $0 [--fix] [--upgrade] [--subnet=CIDR]

Options:
  --fix            Attempt to fix detected issues (dirs, sysctl, bpffs, eBPF NAT)
  --upgrade        Fix issues and install/upgrade dependencies:
                     cloud-hypervisor ${CH_VERSION}
  --subnet=CIDR    Subnet for eBPF host NAT rules (default: ${KUMABOX_EBPF_SUBNET})

Environment variables:
  CH_VERSION           Cloud Hypervisor version (default: ${CH_VERSION})
  KUMABOX_ROOT_DIR / KUMABOX_RUN_DIR / KUMABOX_LOG_DIR
  KUMABOX_EBPF_SUBNET / KUMABOX_EBPF_PREFIX
EOF
            exit 0
            ;;
    esac
done

# ---------------------------------------------------------------------------
# Output helpers
# ---------------------------------------------------------------------------
PASS=0; WARN=0; FAIL=0

pass()   { PASS=$((PASS + 1)); printf "  \033[38;5;42m[PASS]\033[0m %s\n" "$1"; }
warn()   { WARN=$((WARN + 1)); printf "  \033[38;5;214m[WARN]\033[0m %s\n" "$1"; }
fail()   { FAIL=$((FAIL + 1)); printf "  \033[38;5;203m[FAIL]\033[0m %s\n" "$1"; }
info()   { printf "  \033[38;5;75m[INFO]\033[0m %s\n" "$1"; }
fixed()  { printf "  \033[38;5;81m[FIXED]\033[0m %s\n" "$1"; }
header() { printf "\n\033[1;38;5;111m%s\033[0m\n" "$1"; }

# ---------------------------------------------------------------------------
# 1. Binary dependencies
# ---------------------------------------------------------------------------
header "Binary dependencies"

# Map binary name -> apt package name for auto-install.
bin_to_pkg() {
    case "$1" in
        mkfs.erofs) echo "erofs-utils" ;;
        mkfs.ext4)  echo "e2fsprogs" ;;
        *)          echo "" ;;
    esac
}

# Mirror the runtime floor in images/oci/erofs.go: erofs-utils < 1.8 tar mode
# silently corrupts layers, so doctor must not PASS a host kumabox will refuse.
erofs_version_ok() {
    local xy major minor
    xy=$(echo "$1" | grep -oE '[0-9]+\.[0-9]+' | head -1)
    [ -n "$xy" ] || return 1
    major=${xy%%.*}; minor=${xy#*.}
    [ "$major" -gt 1 ] || { [ "$major" -eq 1 ] && [ "$minor" -ge 8 ]; }
}

binary_version() {
    echo "$1" | grep -oE 'v?[0-9]+\.[0-9]+(\.[0-9]+)?' | head -1 | tr -d 'v'
}

version_at_least() {
    local actual="$1" required="$2" actual_major actual_minor required_major required_minor
    [[ "$actual" =~ ^[0-9]+\.[0-9]+ ]] || return 1
    [[ "$required" =~ ^[0-9]+\.[0-9]+ ]] || return 1
    actual_major="${actual%%.*}"
    actual_minor="${actual#*.}"; actual_minor="${actual_minor%%.*}"
    required_major="${required%%.*}"
    required_minor="${required#*.}"; required_minor="${required_minor%%.*}"
    (( 10#$actual_major > 10#$required_major || (10#$actual_major == 10#$required_major && 10#$actual_minor >= 10#$required_minor) ))
}

check_binary() {
    local name="$1"
    if command -v "$name" &>/dev/null; then
        local ver=""
        case "$name" in
            cloud-hypervisor) ver=$("$name" --version 2>/dev/null | head -1) || true ;;
            ch-remote)        ver=$("$name" --version 2>/dev/null | head -1) || true ;;
            mkfs.ext4)        ver=$("$name" -V 2>&1 | head -1) || true ;;
            mkfs.erofs)       ver=$("$name" --version 2>&1 | head -1) || true ;;
        esac
        if { [ "$name" = "cloud-hypervisor" ] || [ "$name" = "ch-remote" ]; } \
            && ! version_at_least "$(binary_version "$ver")" "53.0"; then
            fail "$name (${ver:-unknown}) is older than minimum v53.0 (recommended ${CH_VERSION})"
            return
        fi
        if [ "$name" = "mkfs.erofs" ] && ! erofs_version_ok "$ver"; then
            fail "$name (${ver:-unknown}) is older than 1.8 — tar mode silently corrupts layers; apt ships 1.7.x, install erofs-utils >= 1.8 from source"
            return
        fi
        pass "${name}${ver:+ ($ver)}"
    else
        fail "$name not found in PATH"
        if $FIX; then
            local pkg
            pkg=$(bin_to_pkg "$name")
            if [ -n "$pkg" ] && command -v apt-get &>/dev/null; then
                apt-get install -y "$pkg" &>/dev/null && fixed "apt-get install $pkg" || warn "failed to install $pkg"
                if [ "$name" = "mkfs.erofs" ] && command -v mkfs.erofs &>/dev/null \
                    && ! erofs_version_ok "$(mkfs.erofs --version 2>&1 | head -1)"; then
                    warn "installed mkfs.erofs is still older than 1.8 — install erofs-utils from source"
                fi
            fi
        fi
    fi
}

check_binary cloud-hypervisor
check_binary ch-remote
check_binary mkfs.ext4
check_binary mkfs.erofs

# ---------------------------------------------------------------------------
# 2. KVM access
# ---------------------------------------------------------------------------
header "KVM"

if [ -e /dev/kvm ]; then
    if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
        pass "/dev/kvm accessible"
    else
        fail "/dev/kvm exists but not readable/writable by $(whoami)"
        if $FIX; then
            chmod 666 /dev/kvm 2>/dev/null && fixed "chmod 666 /dev/kvm" || warn "failed to fix (need root?)"
        fi
    fi
else
    fail "/dev/kvm not found (nested virtualization or bare-metal required)"
fi

# ---------------------------------------------------------------------------
# 3. Managed directories
# ---------------------------------------------------------------------------
header "Directories"

check_dir() {
    local dir="$1"
    if [ -d "$dir" ]; then
        pass "$dir"
    else
        fail "$dir does not exist"
        if $FIX; then
            mkdir -p "$dir" && fixed "created $dir" || warn "failed to create $dir"
        fi
    fi
}

check_dir "$KUMABOX_ROOT_DIR"

# SQLite WAL needs coherent shared memory. KumaBox has one metadata engine and
# does not probe or preserve metadata owned by other runtimes.
meta_fstype=$(stat -f -c %T "$KUMABOX_ROOT_DIR" 2>/dev/null || echo unknown)
case "$meta_fstype" in
    nfs*|cifs|smb*|fuse*)
        fail "meta root on $meta_fstype: sqlite WAL needs coherent shared memory; kumabox refuses this filesystem"
        ;;
    *)
        pass "meta root filesystem ($meta_fstype) supports WAL"
        ;;
esac

check_dir "$KUMABOX_RUN_DIR"
check_dir "$KUMABOX_LOG_DIR"
check_dir "${KUMABOX_ROOT_DIR}/meta"
check_dir "${KUMABOX_ROOT_DIR}/images/layers"
check_dir "${KUMABOX_ROOT_DIR}/images/boot"
check_dir "${KUMABOX_ROOT_DIR}/sandboxes"
check_dir "${KUMABOX_ROOT_DIR}/snapshots"
check_dir "${KUMABOX_ROOT_DIR}/staging/imports"
check_dir "${KUMABOX_ROOT_DIR}/staging/snapshots"
check_dir "${KUMABOX_ROOT_DIR}/staging/restores"
check_dir "${KUMABOX_RUN_DIR}/locks/images"
check_dir "${KUMABOX_RUN_DIR}/locks/sandboxes"
check_dir "${KUMABOX_RUN_DIR}/sandboxes"
check_dir "${KUMABOX_LOG_DIR}/sandboxes"

# ---------------------------------------------------------------------------
# 4. Sysctl & eBPF networking
# ---------------------------------------------------------------------------
header "Sysctl & eBPF networking"

check_sysctl() {
    local key="$1"
    local expected="$2"
    local actual
    actual=$(sysctl -n "$key" 2>/dev/null || echo "")
    if [ "$actual" = "$expected" ]; then
        pass "$key = $expected"
    else
        fail "$key = ${actual:-<unset>} (expected $expected)"
        if $FIX; then
            sysctl -w "${key}=${expected}" &>/dev/null && fixed "sysctl -w ${key}=${expected}" || warn "failed to set $key"
        fi
    fi
}

check_sysctl net.ipv4.ip_forward 1

if mountpoint -q /sys/fs/bpf 2>/dev/null; then
    pass "/sys/fs/bpf mounted"
else
    fail "/sys/fs/bpf is not mounted"
    if $FIX; then
        mount -t bpf bpf /sys/fs/bpf 2>/dev/null && fixed "mounted /sys/fs/bpf" || warn "failed to mount /sys/fs/bpf"
    fi
fi

ebpf_helper=""
if command -v kumabox-ebpf >/dev/null 2>&1; then
    ebpf_helper="kumabox-ebpf"
elif [ -x "$(dirname "$0")/kumabox-ebpf.sh" ]; then
    ebpf_helper="$(dirname "$0")/kumabox-ebpf.sh"
fi

if [ -n "$ebpf_helper" ]; then
    if "$ebpf_helper" check "$KUMABOX_EBPF_SUBNET" "$KUMABOX_EBPF_PREFIX" >/dev/null 2>&1; then
        pass "eBPF host NAT/forwarding (${KUMABOX_EBPF_SUBNET}, prefix ${KUMABOX_EBPF_PREFIX})"
    else
        warn "eBPF host NAT/forwarding (${KUMABOX_EBPF_SUBNET}) is not configured"
        if $FIX; then
            "$ebpf_helper" setup "$KUMABOX_EBPF_SUBNET" "$KUMABOX_EBPF_PREFIX" >/dev/null 2>&1 \
                && fixed "configured eBPF host NAT/forwarding (${KUMABOX_EBPF_SUBNET})" \
                || warn "failed to configure eBPF host rules"
        fi
    fi
else
    warn "kumabox-ebpf helper not found in PATH"
fi

# ---------------------------------------------------------------------------
# 5. Upgrade / Install
# ---------------------------------------------------------------------------
if $UPGRADE; then
    tmpdir=$(mktemp -d)
    trap 'rm -rf "$tmpdir"' EXIT

    header "Install cloud-hypervisor ${CH_VERSION}"

    current_ch=""
    if command -v cloud-hypervisor &>/dev/null; then
        current_ch=$(cloud-hypervisor --version 2>/dev/null | head -1) || true
    fi
    if version_at_least "$(binary_version "$current_ch")" "${CH_VERSION#v}"; then
        info "keeping installed cloud-hypervisor (${current_ch})"
    else
        ch_url="https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/${CH_VERSION}/cloud-hypervisor-static${CH_SUFFIX}"
        ch_dest="/usr/local/bin/cloud-hypervisor"
        info "downloading ${ch_url}"
        if curl -fsSL -o "${tmpdir}/cloud-hypervisor" "$ch_url"; then
            install -m 0755 "${tmpdir}/cloud-hypervisor" "$ch_dest"
            # virtio-net requires CAP_NET_ADMIN for tap devices
            setcap cap_net_admin+ep "$ch_dest" 2>/dev/null || true
            fixed "cloud-hypervisor ${CH_VERSION} -> ${ch_dest}"
        else
            fail "failed to download cloud-hypervisor from ${ch_url}"
        fi
    fi

    header "Install ch-remote ${CH_VERSION}"

    current_chr=""
    if command -v ch-remote &>/dev/null; then
        current_chr=$(ch-remote --version 2>/dev/null | head -1) || true
    fi
    if version_at_least "$(binary_version "$current_chr")" "${CH_VERSION#v}"; then
        info "keeping installed ch-remote (${current_chr})"
    else
        chr_url="https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/${CH_VERSION}/ch-remote-static${CH_SUFFIX}"
        chr_dest="/usr/local/bin/ch-remote"
        info "downloading ${chr_url}"
        if curl -fsSL -o "${tmpdir}/ch-remote" "$chr_url"; then
            install -m 0755 "${tmpdir}/ch-remote" "$chr_dest"
            fixed "ch-remote ${CH_VERSION} -> ${chr_dest}"
        else
            fail "failed to download ch-remote from ${chr_url}"
        fi
    fi
fi

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
header "Summary"
printf "  \033[38;5;42m%d passed\033[0m · \033[38;5;214m%d warnings\033[0m · \033[38;5;203m%d failed\033[0m\n\n" \
    "$PASS" "$WARN" "$FAIL"

if [ "$FAIL" -gt 0 ] && ! $FIX; then
    info "Run '$0 --fix' to attempt automatic fixes"
    info "Run '$0 --upgrade' to install/upgrade cloud-hypervisor"
fi

[ "$FAIL" -eq 0 ] || exit 1
