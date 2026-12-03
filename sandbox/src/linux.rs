use crate::{
    guest_result, GuestResult, INPUT_LIMIT, INPUT_MAGIC, RESULT_SIZE,
};
use serde::Deserialize;
use serde_json::json;
use sha2::{Digest, Sha256};
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read, Write};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{MetadataExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::thread;
use std::time::{Duration, Instant};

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

fn write_capsule(source: File, target: &Path) -> io::Result<()> {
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
    file.set_len((16 + length + 511) & !511)?;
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

fn stage(
    config: &Config, jail: &Path, source: File,
) -> io::Result<()> {
    fs::create_dir_all(jail)?;
    copy_image(&config.kernel, &jail.join("kernel"), &config.kernel_sha256, 256 << 20)?;
    copy_image(&config.rootfs, &jail.join("rootfs.ext4"), &config.rootfs_sha256, 16 << 30)?;
    write_capsule(source, &jail.join("input.raw"))?;
    let result = create_file(&jail.join("result.raw"), 0o600)?;
    result.set_len(RESULT_SIZE as u64)?;
    // SAFETY: the descriptor references our newly created file.
    if unsafe { libc::fchown(result.as_raw_fd(), config.vmm_uid, config.vmm_gid) } != 0 {
        return Err(io::Error::last_os_error());
    }
    let data = json!({
        "boot-source": {
            "kernel_image_path": "/kernel",
            "boot_args": "root=/dev/vda ro reboot=k panic=1 random.trust_cpu=on 8250.nr_uarts=0 init=/usr/local/libexec/evolver-guest",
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
    Ok(())
}

pub fn run(config_path: &Path, input: &Path) -> Result<GuestResult, String> {
    run_vm(config_path, input).map_err(|err| err.to_string())
}

fn run_vm(config_path: &Path, input: &Path) -> io::Result<GuestResult> {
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
    let jailer = trusted_path(&config.jailer, false)?;
    let firecracker = trusted_path(&config.firecracker, false)?;
    let jail_base = trusted_path(&config.jail_base, true)?;
    let source = capsule_open(&config, input)?;
    let slot = OpenOptions::new().read(true).write(true).create(true)
        .mode(0o600).custom_flags(libc::O_NOFOLLOW).open(jail_base.join(".slot.lock"))?;
    // SAFETY: the lock is held on a descriptor in the protected jail base.
    if unsafe { libc::flock(slot.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) } != 0 {
        return Err(invalid("sandbox slot is busy or unavailable"));
    }
    let base = tempfile::Builder::new().prefix("vm-").tempdir_in(jail_base)?;
    let executable = firecracker.file_name().ok_or_else(|| invalid("invalid Firecracker filename"))?;
    let id = "evolver";
    let jail = base.path().join(executable).join(id).join("root");
    stage(&config, &jail, source)?;
    let result_path = jail.join("result.raw");
    // Open the real backing file before the VMM starts. Never follow any
    // replacement path written in the jail by a compromised VMM.
    let mut result_file = File::open(result_path)?;
    let stderr_path = base.path().join("jailer.log");
    let stderr = create_file(&stderr_path, 0o600)?;
    let mut child = Command::new(jailer)
        .env_clear()
        .arg("--id").arg(id)
        .arg("--exec-file").arg(&firecracker)
        .arg("--chroot-base-dir").arg(base.path())
        .arg("--uid").arg(config.vmm_uid.to_string())
        .arg("--gid").arg(config.vmm_gid.to_string())
        .arg("--cgroup-version").arg("2")
        .arg("--resource-limit").arg("no-file=128")
        .arg("--resource-limit").arg("fsize=1048576")
        .args(["--", "--no-api", "--config-file", "/vm.json"])
        .stdin(Stdio::null()).stdout(Stdio::null()).stderr(stderr)
        .spawn()?;
    let timeout = Duration::from_secs(config.timeout_seconds);
    let clock = Instant::now();
    let exited = loop {
        match child.try_wait() {
            Ok(Some(status)) => break Some(status),
            Ok(None) if clock.elapsed() < timeout => {
                thread::sleep(Duration::from_millis(20));
            }
            outcome => {
                let _ = child.kill();
                child.wait()?;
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
        let mut details = Vec::new();
        if let Ok(log) = File::open(stderr_path) {
            let _ = log.take(1536).read_to_end(&mut details);
        }
        return Err(io::Error::other(format!(
            "Firecracker exited with {exit_status}: {}",
            String::from_utf8_lossy(&details).trim()
        )));
    }
    let mut data = vec![0; RESULT_SIZE];
    result_file.read_exact(&mut data)?;
    guest_result(&data).map_err(|err| io::Error::new(io::ErrorKind::InvalidData, err))
}
