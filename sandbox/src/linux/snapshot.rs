use super::{create_file, invalid, lock, private_tempdir, trusted_path, vm_error, Operator, Vm};
use crate::{INPUT_LIMIT, RESULT_SIZE};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::fs::{self, File, OpenOptions};
use std::io::{self, BufRead, BufReader, Read, Seek, SeekFrom, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{FileExt, MetadataExt, OpenOptionsExt};
use std::os::unix::net::UnixStream;
use std::path::{Path, PathBuf};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

pub(super) const INPUT_SIZE: u64 = INPUT_LIMIT + 4096;
pub(super) const GUEST_READY: &[u8; 8] = b"EVOSNP1\0";
const RUN_GUEST: &[u8; 8] = b"EVORUN1\0";
const STATE: &str = "vm.state";
const MEMORY: &str = "vm.memory";
const MANIFEST: &str = "manifest.json";
const READY: &str = "prepared";
const SOCKET: &str = "api.sock";
const STATE_LIMIT: u64 = 16 << 20;

#[derive(Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Identity {
    format: u32,
    host_boot: String,
    jailer_sha256: String,
    firecracker_sha256: String,
    kernel_sha256: String,
    rootfs_sha256: String,
    vcpus: u8,
    memory_mib: u32,
}

impl Identity {
    fn new(host: &Operator) -> io::Result<Self> {
        let boot = fs::read_to_string("/proc/sys/kernel/random/boot_id")?;
        let boot = boot.trim();
        if boot.len() != 36 || !boot.bytes().all(|b| b.is_ascii_hexdigit() || b == b'-') {
            return Err(invalid("invalid kernel boot identity"));
        }
        Ok(Self {
            format: 1,
            host_boot: boot.to_owned(),
            jailer_sha256: digest_file(File::open(&host.jailer)?, None, 128 << 20)?.sha256,
            firecracker_sha256: digest_file(File::open(&host.firecracker)?, None, 128 << 20)?.sha256,
            kernel_sha256: host.config.kernel_sha256.to_ascii_lowercase(),
            rootfs_sha256: host.config.rootfs_sha256.to_ascii_lowercase(),
            vcpus: host.config.vcpus,
            memory_mib: host.config.memory_mib,
        })
    }

    fn memory_bytes(&self) -> u64 {
        u64::from(self.memory_mib) << 20
    }
}

#[derive(Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct Asset {
    bytes: u64,
    sha256: String,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Manifest {
    identity: Identity,
    state: Asset,
    memory: Asset,
}

pub(super) struct Store(PathBuf);

impl Store {
    pub(super) fn open(host: &Operator) -> io::Result<Self> {
        let path = host.config.snapshot_dir.as_deref().ok_or_else(|| invalid("snapshot_dir is not configured"))?;
        let path = trusted_path(path, true)?;
        if fs::metadata(&path)?.mode() & 0o077 != 0 || path == host.jail_base {
            return Err(invalid("snapshot_dir must be a dedicated private root-owned directory"));
        }
        Ok(Self(path))
    }

    pub(super) fn lock(&self) -> io::Result<File> {
        lock(&self.0.join(".snapshot.lock"))
    }

    pub(super) fn require_empty(&self) -> io::Result<()> {
        if self.has_prepared()? {
            return Err(invalid("a prepared snapshot already exists"));
        }
        Ok(())
    }

    pub(super) fn has_prepared(&self) -> io::Result<bool> {
        match fs::symlink_metadata(self.0.join(READY)) {
            Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(false),
            Err(err) => Err(err),
            Ok(_) => Ok(true),
        }
    }

    pub(super) fn seal(&self, host: &Operator, jail: &Path) -> io::Result<()> {
        let identity = Identity::new(host)?;
        let sealed = private_tempdir(&self.0, "sealing-")?;
        let memory = self.seal_asset(host.config.vmm_uid, jail, sealed.path(), MEMORY, identity.memory_bytes())?;
        if memory.bytes != identity.memory_bytes() {
            return Err(invalid("Firecracker snapshot memory length is inconsistent"));
        }
        let state = self.seal_asset(host.config.vmm_uid, jail, sealed.path(), STATE, STATE_LIMIT)?;
        let manifest = create_file(&sealed.path().join(MANIFEST), 0o400)?;
        serde_json::to_writer(&manifest, &Manifest { identity, state, memory })?;
        manifest.sync_all()?;
        File::open(sealed.path())?.sync_all()?;
        fs::rename(sealed.path(), self.0.join(READY))?;
        File::open(&self.0)?.sync_all()
    }

    fn seal_asset(&self, uid: u32, jail: &Path, sealed: &Path, name: &str, limit: u64) -> io::Result<Asset> {
        let original = open_regular(&jail.join(name), uid, false)?;
        let destination = create_file(&sealed.join(name), 0o400)?;
        digest_file(original, Some(destination), limit)
    }

    pub(super) fn consume_into(&self, host: &Operator, jail: &Path) -> io::Result<()> {
        let prepared = self.0.join(READY);
        let info = fs::symlink_metadata(&prepared).map_err(|err| {
            if err.kind() == io::ErrorKind::NotFound {
                invalid("no prepared S0 snapshot is available")
            } else {
                err
            }
        })?;
        if !info.is_dir() || info.uid() != 0 || info.mode() & 0o077 != 0 {
            return Err(invalid("snapshot bundle must be a private root-owned directory"));
        }
        let data = open_regular(&prepared.join(MANIFEST), 0, true)?;
        if data.metadata()?.len() > 4096 {
            return Err(invalid("snapshot manifest exceeds its fixed bound"));
        }
        let manifest: Manifest = serde_json::from_reader(data.take(4097))?;
        if manifest.identity != Identity::new(host)? || manifest.memory.bytes != manifest.identity.memory_bytes() {
            return Err(invalid("snapshot is incompatible with this host boot, binary, image or VM configuration"));
        }
        for (name, expected, limit) in [(STATE, manifest.state, STATE_LIMIT), (MEMORY, manifest.memory, manifest.identity.memory_bytes())] {
            let original = open_regular(&prepared.join(name), 0, true)?;
            let read_only = create_file(&jail.join(name), 0o444)?;
            if digest_file(original, Some(read_only), limit)? != expected {
                return Err(invalid("snapshot asset failed SHA-256 verification"));
            }
        }
        // Commit the one-time claim before any candidate runs. A crash after
        // this rename cannot promote the claimed snapshot back to prepared.
        let claimed = private_tempdir(&self.0, "consumed-")?;
        fs::rename(&prepared, claimed.path().join(READY))?;
        File::open(claimed.path())?.sync_all()?;
        File::open(&self.0)?.sync_all()
    }
}

fn open_regular(path: &Path, uid: u32, sealed: bool) -> io::Result<File> {
    let file = OpenOptions::new().read(true).custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK).open(path)?;
    let info = file.metadata()?;
    if !info.is_file() || info.uid() != uid || info.nlink() != 1 || (sealed && info.mode() & 0o377 != 0) {
        return Err(invalid("snapshot asset is not an immutable, single-owner file"));
    }
    Ok(file)
}

fn digest_file(mut input: File, mut output: Option<File>, limit: u64) -> io::Result<Asset> {
    let length = input.metadata()?.len();
    if length == 0 || length > limit {
        return Err(invalid("snapshot asset exceeds size bounds"));
    }
    let mut digest = Sha256::new();
    let mut buffer = vec![0; 128 * 1024];
    let mut bytes = 0;
    while bytes < length {
        let count = buffer.len().min((length - bytes) as usize);
        let chunk = &mut buffer[..count];
        input.read_exact(chunk)?;
        digest.update(&*chunk);
        if let Some(output) = output.as_mut() {
            if chunk.iter().all(|value| *value == 0) {
                output.seek(SeekFrom::Current(count as i64))?;
            } else {
                output.write_all(chunk)?;
            }
        }
        bytes += count as u64;
    }
    if input.read(&mut buffer[..1])? != 0 {
        return Err(invalid("snapshot asset changed while reading"));
    }
    if let Some(output) = output {
        output.set_len(length)?;
        output.sync_all()?;
    }
    Ok(Asset { bytes, sha256: format!("{:x}", digest.finalize()) })
}

fn arm_guest(result: &File) -> io::Result<()> {
    let now: u64 = SystemTime::now().duration_since(UNIX_EPOCH)
        .ok().and_then(|d| d.as_nanos().try_into().ok()).ok_or_else(|| invalid("unsupported host clock"))?;
    let mut gate = [0; 16];
    gate[..8].copy_from_slice(RUN_GUEST);
    gate[8..].copy_from_slice(&now.to_be_bytes());
    result.write_all_at(&gate, (RESULT_SIZE - 4096) as u64)
}

pub(super) fn create(host: &Operator, jail: &Path, vm: &mut Vm, log: &Path, deadline: Instant) -> io::Result<()> {
    request(connect(host, jail, vm, log, deadline)?, "PATCH", "/vm", json!({"state": "Paused"}), deadline)?;
    request(connect(host, jail, vm, log, deadline)?, "PUT", "/snapshot/create", json!({
        "snapshot_type": "Full", "snapshot_path": format!("/{STATE}"), "mem_file_path": format!("/{MEMORY}"),
    }), deadline)
}

pub(super) fn restore(host: &Operator, jail: &Path, vm: &mut Vm, log: &Path, result: &File, deadline: Instant) -> io::Result<()> {
    request(connect(host, jail, vm, log, deadline)?, "PUT", "/snapshot/load", json!({
        "snapshot_path": format!("/{STATE}"),
        "mem_backend": {"backend_type": "File", "backend_path": format!("/{MEMORY}")},
        "resume_vm": false,
    }), deadline)?;
    let api = connect(host, jail, vm, log, deadline)?;
    arm_guest(result)?;
    // Retain only this connected stream when starting the candidate. The
    // runner never serves a management interface to the guest or submitter.
    fs::remove_file(jail.join(SOCKET))?;
    request(api, "PATCH", "/vm", json!({"state": "Resumed"}), deadline)
}

fn connect(host: &Operator, jail: &Path, vm: &mut Vm, log: &Path, deadline: Instant) -> io::Result<UnixStream> {
    let dir = File::open(jail)?;
    // Linux pathname sockets are limited to 108 bytes even when the jail's
    // base path is longer. The descriptor keeps this directory anchored.
    let path = PathBuf::from(format!("/proc/self/fd/{}", dir.as_raw_fd())).join(SOCKET);
    loop {
        match UnixStream::connect(&path) {
            Ok(stream) => {
                let mut credentials = libc::ucred {pid: 0, uid: 0, gid: 0};
                let mut len = std::mem::size_of_val(&credentials) as libc::socklen_t;
                // SAFETY: the kernel writes only to the sized credentials buffer.
                let status = unsafe { libc::getsockopt(stream.as_raw_fd(), libc::SOL_SOCKET, libc::SO_PEERCRED,
                    (&mut credentials as *mut libc::ucred).cast(), &mut len) };
                if status != 0 {
                    return Err(io::Error::last_os_error());
                }
                if len as usize != std::mem::size_of_val(&credentials) || credentials.pid as u32 != vm.0.id()
                    || credentials.uid != host.config.vmm_uid || credentials.gid != host.config.vmm_gid {
                    return Err(invalid("unexpected credentials on Firecracker API socket"));
                }
                return Ok(stream);
            }
            Err(err) if matches!(err.kind(), io::ErrorKind::NotFound | io::ErrorKind::ConnectionRefused) => {
                if let Some(status) = vm.0.try_wait()? {
                    return Err(vm_error(status, log));
                }
                if Instant::now() >= deadline {
                    return Err(io::Error::other("Firecracker API socket did not become ready"));
                }
                thread::sleep(Duration::from_millis(20));
            }
            Err(err) => return Err(err),
        }
    }
}

fn request(mut stream: UnixStream, method: &str, path: &str, body: Value, deadline: Instant) -> io::Result<()> {
    let timeout = deadline.checked_duration_since(Instant::now()).filter(|d| !d.is_zero())
        .ok_or_else(|| io::Error::other("snapshot operation exceeded its time limit"))?;
    stream.set_read_timeout(Some(timeout))?;
    stream.set_write_timeout(Some(timeout))?;
    let body = serde_json::to_vec(&body)?;
    write!(stream, "{method} {path} HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n", body.len())?;
    stream.write_all(&body)?;
    let mut response = BufReader::new(stream.take(8192));
    let mut line = String::new();
    response.read_line(&mut line)?;
    let mut fields = line.split_ascii_whitespace();
    let protocol = fields.next();
    let code = fields.next().and_then(|value| value.parse::<u16>().ok());
    if protocol != Some("HTTP/1.1") || code.is_none() {
        return Err(io::Error::other(format!("invalid Firecracker response for {path}")));
    }
    if code == Some(204) {
        return Ok(());
    }
    let mut length = 0;
    loop {
        line.clear();
        if response.read_line(&mut line)? == 0 || line == "\r\n" {
            break;
        }
        if let Some((name, value)) = line.split_once(':') {
            if name.eq_ignore_ascii_case("content-length") {
                length = value.trim().parse::<usize>().unwrap_or(0).min(2048);
            }
        }
    }
    let mut error = vec![0; length];
    response.read_exact(&mut error)?;
    Err(io::Error::other(format!("Firecracker returned {} for {path}: {}", code.unwrap(), String::from_utf8_lossy(&error))))
}
