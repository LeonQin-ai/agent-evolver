use crate::{
    guest_result, GuestResult, INPUT_LIMIT, INPUT_MAGIC, RESULT_SIZE,
};
use serde::Deserialize;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{FileExt, MetadataExt, OpenOptionsExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitStatus, Stdio};
use std::thread;
use std::time::{Duration, Instant};

mod snapshot;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Config {
    jailer: PathBuf,
    firecracker: PathBuf,
    jail_base: PathBuf,
    input_dir: PathBuf,
    input_uid: u32,
    vmm_uid: u32,
    vmm_gid: u32,
    kernel: PathBuf,
    kernel_sha256: String,
    rootfs: PathBuf,
    rootfs_sha256: String,
    vcpus: u8,
    memory_mib: u32,
    timeout_seconds: u64,
    snapshot_dir: Option<PathBuf>,
    #[serde(default)]
    snapshot_prepare_on_demand: bool,
}

fn invalid(message: &str) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidInput, message)
}

// Root-owned parent directories keep operator paths stable while the jailed
// process runs. Only the final source spool directory may be operator-writable.
fn trusted_path(path: &Path, directory: bool) -> io::Result<PathBuf> {
    if !path.is_absolute() {
        return Err(invalid("operator configuration paths must be absolute"));
    }
    let path = path.canonicalize()?;
    for ancestor in path.ancestors() {
        let metadata = fs::symlink_metadata(ancestor)?;
        let expected_dir = directory || ancestor != path.as_path();
        if metadata.uid() != 0
            || metadata.mode() & 0o022 != 0
            || if expected_dir {
                !metadata.is_dir()
            } else {
                !metadata.is_file()
            }
        {
            return Err(invalid("operator paths must be root-owned and protected"));
        }
    }
    Ok(path)
}

fn capsule_open(config: &Config, source: &Path) -> io::Result<File> {
    let parent = config.input_dir.parent().ok_or_else(|| invalid("invalid input spool"))?;
    let spool = trusted_path(parent, true)?.join(
        config.input_dir.file_name().ok_or_else(|| invalid("invalid input spool name"))?,
    );
    let metadata = fs::symlink_metadata(&spool)?;
    if !metadata.is_dir()
        || (metadata.uid() != 0 && metadata.uid() != config.input_uid)
        || metadata.mode() & 0o022 != 0
        || !source.is_absolute()
        || source.parent() != Some(spool.as_path())
    {
        return Err(invalid("input must be a direct file in the protected source spool"));
    }
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(source)?;
    let info = file.metadata()?;
    if !info.is_file() || info.uid() != config.input_uid || info.nlink() != 1
        || info.len() == 0 || info.len() > INPUT_LIMIT
    {
        return Err(invalid("input must be a regular spool-owned file between 1 byte and 64 MiB"));
    }
    Ok(file)
}

fn create_file(path: &Path, mode: u32) -> io::Result<File> {
    OpenOptions::new()
        .write(true)
        .create_new(true)
        .mode(mode)
        .open(path)
}

fn private_tempdir(parent: &Path, prefix: &str) -> io::Result<tempfile::TempDir> {
    tempfile::Builder::new()
        .prefix(prefix)
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir_in(parent)
}

fn write_capsule(source: File, target: &Path, fixed_size: bool) -> io::Result<()> {
    let length = source.metadata()?.len();
    if length == 0 || length > INPUT_LIMIT {
        return Err(invalid("input exceeds the 64 MiB staging limit"));
    }
    let mut file = create_file(target, 0o444)?;
    file.write_all(INPUT_MAGIC)?;
    file.write_all(&length.to_be_bytes())?;
    let written = io::copy(&mut source.take(length + 1), &mut file)?;
    if written != length {
        return Err(invalid("input changed during staging"));
    }
    file.set_len(if fixed_size { snapshot::INPUT_SIZE } else { (16 + length + 511) & !511 })?;
    Ok(())
}

fn copy_image(source: &Path, target: &Path, expected: &str, limit: u64) -> io::Result<()> {
    if expected.len() != 64 || !expected.bytes().all(|ch| ch.is_ascii_hexdigit()) {
        return Err(invalid("image SHA-256 must be a 64-character hex string"));
    }
    let input = File::open(trusted_path(source, false)?)?;
    let length = input.metadata()?.len();
    if length == 0 || length > limit {
        return Err(invalid("trusted image exceeds size bounds"));
    }
    let mut input = input.take(length + 1);
    let mut output = create_file(target, 0o444)?;
    let mut digest = Sha256::new();
    let mut buffer = vec![0; 128 * 1024];
    let mut bytes = 0;
    loop {
        let count = input.read(&mut buffer)?;
        if count == 0 {
            break;
        }
        bytes += count as u64;
        digest.update(&buffer[..count]);
        output.write_all(&buffer[..count])?;
    }
    if bytes != length || !format!("{:x}", digest.finalize()).eq_ignore_ascii_case(expected) {
        return Err(invalid("trusted image does not match its configured SHA-256"));
    }
    Ok(())
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Mode {
    Cold,
    Prepare,
    Restore,
}

fn stage(config: &Config, jail: &Path, mode: Mode, source: Option<File>) -> io::Result<File> {
    fs::create_dir_all(jail)?;
    copy_image(&config.kernel, &jail.join("kernel"), &config.kernel_sha256, 256 << 20)?;
    copy_image(&config.rootfs, &jail.join("rootfs.ext4"), &config.rootfs_sha256, 16 << 30)?;
    let input_path = jail.join("input.raw");
    if let Some(source) = source {
        write_capsule(source, &input_path, mode == Mode::Restore)?;
    } else {
        create_file(&input_path, 0o444)?.set_len(snapshot::INPUT_SIZE)?;
    }
    let result_path = jail.join("result.raw");
    let result = OpenOptions::new().read(true).write(true).create_new(true).mode(0o600).open(result_path)?;
    result.set_len(RESULT_SIZE as u64)?;
    // SAFETY: the descriptor references our newly created file.
    if unsafe { libc::fchown(result.as_raw_fd(), config.vmm_uid, config.vmm_gid) } != 0 {
        return Err(io::Error::last_os_error());
    }
    // Hold the descriptor before the VMM can replace result.raw in its jail.
    if mode == Mode::Restore {
        return Ok(result);
    }
    let mut args = "root=/dev/vda ro reboot=k panic=1 random.trust_cpu=on 8250.nr_uarts=0 init=/usr/local/libexec/evolver-guest".to_owned();
    if mode == Mode::Prepare {
        args.push_str(" evolver.snapshot=1");
    }
    let data = json!({
        "boot-source": {
            "kernel_image_path": "/kernel",
            "boot_args": args,
        },
        "drives": [
            {"drive_id":"rootfs","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":true},
            {"drive_id":"input","path_on_host":"/input.raw","is_root_device":false,"is_read_only":true},
            {"drive_id":"result","path_on_host":"/result.raw","is_root_device":false,"is_read_only":false},
        ],
        "machine-config": {
            "vcpu_count": config.vcpus,
            "mem_size_mib": config.memory_mib,
            "smt": false,
        },
        "network-interfaces": [],
    });
    serde_json::to_writer(create_file(&jail.join("vm.json"), 0o444)?, &data)?;
    Ok(result)
}

pub fn run(config_path: &Path, input: &Path) -> Result<GuestResult, String> {
    run_vm(config_path, input).map_err(|err| err.to_string())
}

pub fn prepare(config_path: &Path) -> Result<(), String> {
    prepare_snapshot(config_path).map_err(|err| err.to_string())
}

struct Operator {
    config: Config,
    jailer: PathBuf,
    firecracker: PathBuf,
    jail_base: PathBuf,
}

fn operator(config_path: &Path) -> io::Result<Operator> {
    // SAFETY: getuid/geteuid do not access memory or modify state.
    if unsafe { libc::getuid() != 0 || libc::geteuid() != 0 } {
        return Err(invalid("run the jailer adapter through a trusted root-owned service"));
    }
    if !Path::new("/dev/kvm").exists() {
        return Err(invalid("/dev/kvm is unavailable"));
    }
    let config_data = File::open(trusted_path(config_path, false)?)?;
    if config_data.metadata()?.len() > 16 * 1024 {
        return Err(invalid("operator configuration exceeds 16 KiB"));
    }
    let config: Config = serde_json::from_reader(config_data.take(16 * 1024 + 1))?;
    if config.input_uid == 0 || config.vmm_uid == 0 || config.vmm_gid == 0
        || config.vmm_uid == config.input_uid || !(1..=16).contains(&config.vcpus)
        || !(256..=16384).contains(&config.memory_mib)
        || !(1..=900).contains(&config.timeout_seconds)
    {
        return Err(invalid("invalid guest resources or service identities"));
    }
    if config.snapshot_prepare_on_demand && config.snapshot_dir.is_none() {
        return Err(invalid("snapshot_prepare_on_demand requires snapshot_dir"));
    }
    let jailer = trusted_path(&config.jailer, false)?;
    let firecracker = trusted_path(&config.firecracker, false)?;
    let jail_base = trusted_path(&config.jail_base, true)?;
    Ok(Operator { config, jailer, firecracker, jail_base })
}

fn lock(path: &Path) -> io::Result<File> {
    let file = OpenOptions::new().read(true).write(true).create(true)
        .mode(0o600).custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK).open(path)?;
    let info = file.metadata()?;
    if !info.is_file() || info.uid() != 0 || info.nlink() != 1 || info.mode() & 0o077 != 0 {
        return Err(invalid("lock must be a private root-owned file"));
    }
    // SAFETY: the lock is held on a descriptor in a protected directory.
    if unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } != 0 {
        return Err(invalid("sandbox slot is busy or unavailable"));
    }
    Ok(file)
}

struct Vm(Child);

impl Drop for Vm {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn jail_root(base: &Path, operator: &Operator) -> io::Result<PathBuf> {
    let executable = operator.firecracker.file_name().ok_or_else(|| invalid("invalid Firecracker filename"))?;
    Ok(base.join(executable).join("evolver").join("root"))
}

fn launch(operator: &Operator, base: &Path, stderr: &Path, mode: Mode) -> io::Result<Vm> {
    let config = &operator.config;
    let id = "evolver";
    let args = match mode {
        Mode::Cold => &["--no-api", "--config-file", "/vm.json"][..],
        Mode::Prepare => &["--api-sock", "/api.sock", "--config-file", "/vm.json"],
        Mode::Restore => &["--api-sock", "/api.sock"],
    };
    let max_file = if mode == Mode::Prepare { u64::from(config.memory_mib) << 20 } else { 1 << 20 };
    let child = Command::new(&operator.jailer).env_clear()
        .arg("--id").arg(id)
        .arg("--exec-file").arg(&operator.firecracker)
        .arg("--chroot-base-dir").arg(base)
        .arg("--uid").arg(config.vmm_uid.to_string())
        .arg("--gid").arg(config.vmm_gid.to_string())
        .arg("--cgroup-version").arg("2")
        .arg("--resource-limit").arg("no-file=128")
        .arg("--resource-limit").arg(format!("fsize={max_file}"))
        .arg("--").args(args)
        .stdin(Stdio::null()).stdout(Stdio::null()).stderr(create_file(stderr, 0o600)?)
        .spawn()?;
    Ok(Vm(child))
}

fn vm_error(exit_status: ExitStatus, log: &Path) -> io::Error {
    let mut details = Vec::new();
    if let Ok(log) = File::open(log) {
        let _ = log.take(1536).read_to_end(&mut details);
    }
    io::Error::other(format!("Firecracker exited with {exit_status}: {}", String::from_utf8_lossy(&details).trim()))
}

fn prepare_snapshot(config_path: &Path) -> io::Result<()> {
    let operator = operator(config_path)?;
    let store = snapshot::Store::open(&operator)?;
    let _slot = lock(&operator.jail_base.join(".slot.lock"))?;
    let _store_lock = store.lock()?;
    let deadline = Instant::now() + Duration::from_secs(operator.config.timeout_seconds);
    prepare_in_slot(&operator, &store, deadline)
}

fn prepare_in_slot(operator: &Operator, store: &snapshot::Store, deadline: Instant) -> io::Result<()> {
    store.require_empty()?;
    let base = private_tempdir(&operator.jail_base, "vm-")?;
    let jail = jail_root(base.path(), operator)?;
    let result = stage(&operator.config, &jail, Mode::Prepare, None)?;
    let log = base.path().join("jailer.log");
    if Instant::now() >= deadline {
        return Err(io::Error::other("snapshot staging consumed the execution time limit"));
    }
    let mut vm = launch(operator, base.path(), &log, Mode::Prepare)?;
    let mut marker = [0; 8];
    loop {
        result.read_exact_at(&mut marker, 0)?;
        if &marker == snapshot::GUEST_READY {
            break;
        }
        if let Some(status) = vm.0.try_wait()? {
            return Err(vm_error(status, &log));
        }
        if Instant::now() >= deadline {
            return Err(io::Error::other("trusted guest did not reach the S0 barrier"));
        }
        thread::sleep(Duration::from_millis(20));
    }
    snapshot::create(operator, &jail, &mut vm, &log, deadline)?;
    drop(vm);
    store.seal(operator, &jail)
}

fn run_vm(config_path: &Path, input: &Path) -> io::Result<GuestResult> {
    let operator = operator(config_path)?;
    let config = &operator.config;
    let source = capsule_open(config, input)?;
    let _slot = lock(&operator.jail_base.join(".slot.lock"))?;
    let timeout = Duration::from_secs(config.timeout_seconds);
    let deadline = Instant::now() + timeout;
    let store = config.snapshot_dir.as_ref().map(|_| snapshot::Store::open(&operator)).transpose()?;
    let store_lock = store.as_ref().map(snapshot::Store::lock).transpose()?;
    if let Some(store) = &store {
        if !store.has_prepared()? {
            if !config.snapshot_prepare_on_demand {
                return Err(invalid("no prepared S0 snapshot is available"));
            }
            prepare_in_slot(&operator, store, deadline)?;
        }
    }
    let base = private_tempdir(&operator.jail_base, "vm-")?;
    let jail = jail_root(base.path(), &operator)?;
    let mode = if store.is_some() { Mode::Restore } else { Mode::Cold };
    let mut result_file = stage(config, &jail, mode, Some(source))?;
    if let Some(store) = &store {
        if Instant::now() >= deadline {
            return Err(io::Error::other("snapshot staging consumed the execution time limit"));
        }
        store.consume_into(&operator, &jail)?;
    }
    drop(store_lock);
    let log = base.path().join("jailer.log");
    let deadline = if mode == Mode::Restore { deadline } else { Instant::now() + timeout };
    if Instant::now() >= deadline {
        return Err(io::Error::other("snapshot verification consumed the execution time limit"));
    }
    let mut vm = launch(&operator, base.path(), &log, mode)?;
    if mode == Mode::Restore {
        snapshot::restore(&operator, &jail, &mut vm, &log, &result_file, deadline)?;
    }
    let exited = loop {
        match vm.0.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if Instant::now() < deadline => {
                thread::sleep(Duration::from_millis(20));
            }
            outcome => {
                let _ = outcome?;
                break None;
            }
        }
    };
    let Some(exit_status) = exited else {
        return Ok(GuestResult {
            status: "timeout".into(),
            exit_code: None,
            output: None,
            output_truncated: false,
            error: None,
        });
    };
    if !exit_status.success() {
        return Err(vm_error(exit_status, &log));
    }
    let mut data = vec![0; RESULT_SIZE];
    result_file.read_exact(&mut data)?;
    guest_result(&data).map_err(|err| io::Error::new(io::ErrorKind::InvalidData, err))
}
