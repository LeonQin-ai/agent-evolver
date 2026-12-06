#!/usr/bin/env bash
set -euo pipefail

# Run only in a disposable Linux x86_64 runner that provides KVM and sudo.
test "$(uname -m)" = x86_64
test -c /dev/kvm || { echo 'The runner does not expose /dev/kvm.' >&2; exit 1; }
base=$(sudo mktemp -d /var/lib/evolver-ci.XXXXXXXX)
download=$(mktemp -d)
trap 'sudo rm -rf -- "$base"; rm -rf -- "$download"' EXIT
sudo chmod 0755 "$base"
sudo install -d -m 0755 "$base/jails" "$base/guest"
sudo install -d -m 0700 "$base/snapshots"
sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" "$base/inbox"

version=v1.14.0
asset="firecracker-$version-x86_64.tgz"
curl -fsSL --retry 4 --max-time 90 -o "$download/$asset" "https://github.com/firecracker-microvm/firecracker/releases/download/$version/$asset"
printf '%s  %s\n' b0c60364661f396b92e350cb9d03e2e0c2140c4c24b1e48830eb7f79eb73e153 "$download/$asset" | sha256sum -c -
tar -xzf "$download/$asset" -C "$download"
sudo install -m 0755 "$download/release-$version-x86_64/firecracker-$version-x86_64" "$base/firecracker"
sudo install -m 0755 "$download/release-$version-x86_64/jailer-$version-x86_64" "$base/jailer"

bucket=https://s3.amazonaws.com/spec.ccfc.min
prefix=$(curl -fsSL --retry 4 --max-time 45 "$bucket?list-type=2&prefix=firecracker-ci/&delimiter=/" |
    grep -oP '(?<=<Prefix>)firecracker-ci/[0-9]{8}-[^/]+/(?=</Prefix>)' | sort | tail -1)
test -n "$prefix"
kernel_key=$(curl -fsSL --retry 4 --max-time 45 "$bucket?list-type=2&prefix=${prefix}x86_64/vmlinux-6.1." |
    grep -oP '(?<=<Key>)firecracker-ci/[0-9]{8}-[^/]+/x86_64/vmlinux-6\.1\.[0-9]+(?=</Key>)' | sort -V | tail -1)
test -n "$kernel_key"
curl -fsSL --retry 4 --max-time 90 "$bucket/$kernel_key" -o "$download/vmlinux"
sudo install -m 0444 "$download/vmlinux" "$base/vmlinux"

sudo apt-get update -qq
sudo apt-get install -y -qq debootstrap
sudo debootstrap --variant=minbase --include=python3,mount noble "$base/guest" https://archive.ubuntu.com/ubuntu/
sudo install -d -m 0755 "$base/guest/usr/local/libexec" "$base/guest/opt/evolver" "$base/guest/work"
sudo install -m 0755 sandbox/guest/evolver-guest "$base/guest/usr/local/libexec/evolver-guest"
sudo install -m 0755 sandbox/guest/smoke-suite "$base/guest/opt/evolver/smoke-suite"
printf '%s\n' '{"argv":["/opt/evolver/smoke-suite"]}' | sudo tee "$base/guest/etc/evolver-suite.json" >/dev/null
sudo truncate -s 1G "$base/rootfs.ext4"
sudo mkfs.ext4 -q -F -d "$base/guest" "$base/rootfs.ext4"
sudo chmod 0444 "$base/rootfs.ext4"

sudo install -m 0755 sandbox/target/release/evolver-sandbox "$base/runner"
cat <<EOF | sudo tee "$base/config.json" >/dev/null
{
  "jailer": "$base/jailer",
  "firecracker": "$base/firecracker",
  "jail_base": "$base/jails",
  "input_dir": "$base/inbox",
  "input_uid": $(id -u),
  "vmm_uid": 23021,
  "vmm_gid": 23021,
  "kernel": "$base/vmlinux",
  "kernel_sha256": "$(sha256sum "$base/vmlinux" | cut -d' ' -f1)",
  "rootfs": "$base/rootfs.ext4",
  "rootfs_sha256": "$(sha256sum "$base/rootfs.ext4" | cut -d' ' -f1)",
  "vcpus": 1,
  "memory_mib": 512,
  "timeout_seconds": 90
}
EOF

cat <<EOF | sudo tee "$base/ci-run" >/dev/null
#!/bin/sh
exec sudo -- "$base/runner" "\$@"
EOF
sudo chmod 0555 "$base/ci-run"
python3 sandbox/smoke_kvm.py --sandbox "$base/ci-run" --config "$base/config.json" --spool "$base/inbox"

sed "/\"jail_base\"/a\\  \"snapshot_dir\": \"$base/snapshots\"," "$base/config.json" | sudo tee "$base/snapshot.json" >/dev/null
warm() {
    python3 sandbox/smoke_kvm.py --sandbox "$base/ci-run" --config "$base/snapshot.json" --spool "$base/inbox" "$@"
}
sudo "$base/runner" snapshot-prepare --config "$base/snapshot.json"
warm --marker warm-first
warm --expect-error 'no prepared S0 snapshot is available'
sudo "$base/runner" snapshot-prepare --config "$base/snapshot.json"
warm --marker warm-second
sed '/"snapshot_dir"/a\  "snapshot_prepare_on_demand": true,' "$base/snapshot.json" | sudo tee "$base/on-demand.json" >/dev/null
on_demand() {
    python3 sandbox/smoke_kvm.py --sandbox "$base/ci-run" --config "$base/on-demand.json" --spool "$base/inbox" "$@"
}
on_demand --marker auto-first
on_demand --marker auto-second
sudo "$base/runner" snapshot-prepare --config "$base/snapshot.json"
sed 's/"memory_mib": 512/"memory_mib": 1024/' "$base/snapshot.json" | sudo tee "$base/incompatible.json" >/dev/null
python3 sandbox/smoke_kvm.py --sandbox "$base/ci-run" --config "$base/incompatible.json" --spool "$base/inbox" \
    --expect-error 'snapshot is incompatible'
printf 'tamper' | sudo tee -a "$base/snapshots/prepared/vm.state" >/dev/null
warm --expect-error 'snapshot asset failed SHA-256 verification'
on_demand --expect-error 'snapshot asset failed SHA-256 verification'
