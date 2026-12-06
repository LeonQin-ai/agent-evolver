use serde::{Deserialize, Serialize};
use std::ffi::OsString;
use std::io::{self, Write};
use std::path::PathBuf;
use std::process::ExitCode;
use std::time::Instant;

#[cfg(all(target_os = "linux", target_arch = "x86_64"))]
mod linux;

const INPUT_MAGIC: &[u8; 8] = b"EVOINP1\0";
const INPUT_LIMIT: u64 = 64 * 1024 * 1024;
const RESULT_MAGIC: &[u8; 8] = b"EVOSBX1\0";
const RESULT_SIZE: usize = 512 * 1024;
const OUTPUT_LIMIT: usize = 32 * 1024;

#[derive(Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct GuestResult {
    status: String,
    exit_code: Option<i32>,
    output: Option<String>,
    #[serde(default)]
    output_truncated: bool,
    error: Option<String>,
}

#[derive(Serialize)]
struct Report {
    status: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    exit_code: Option<i32>,
    duration_ms: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    output: Option<String>,
    output_truncated: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
}

fn guest_result(data: &[u8]) -> Result<GuestResult, String> {
    if data.len() != RESULT_SIZE || !data.starts_with(RESULT_MAGIC) {
        return Err("missing or malformed guest result disk".into());
    }
    let size = u64::from_be_bytes(data[8..16].try_into().unwrap());
    if size == 0 || size > (RESULT_SIZE - 16) as u64 {
        return Err("invalid guest result length".into());
    }
    let result: GuestResult = serde_json::from_slice(&data[16..16 + size as usize])
        .map_err(|err| format!("invalid guest result JSON: {err}"))?;
    match (&*result.status, result.exit_code, &result.output, &result.error) {
        ("passed", Some(0), Some(output), None)
        | ("failed", Some(-255..=-1 | 1..=255), Some(output), None)
            if output.len() <= OUTPUT_LIMIT =>
        {
            Ok(result)
        }
        ("error", None, None, Some(error)) if !error.is_empty() && error.len() <= 2048 => {
            Err(format!("guest supervisor: {error}"))
        }
        _ => Err("inconsistent guest result".into()),
    }
}

enum Invocation {
    Run(PathBuf, PathBuf),
    Prepare(PathBuf),
}

fn flags(mut args: impl Iterator<Item = OsString>) -> Option<Invocation> {
    let command = args.next()?;
    let mut config = None;
    let mut input = None;
    while let Some(arg) = args.next() {
        if arg == "--config" && config.is_none() {
            config = Some(PathBuf::from(args.next()?));
        } else if arg == "--input" && input.is_none() {
            input = Some(PathBuf::from(args.next()?));
        } else {
            return None;
        }
    }
    match (command.to_str()?, config?, input) {
        ("run", config, Some(input)) => Some(Invocation::Run(config, input)),
        ("snapshot-prepare", config, None) => Some(Invocation::Prepare(config)),
        _ => None,
    }
}

fn run(config: PathBuf, input: PathBuf) -> Result<GuestResult, String> {
    #[cfg(all(target_os = "linux", target_arch = "x86_64"))]
    return linux::run(&config, &input);
    #[cfg(not(all(target_os = "linux", target_arch = "x86_64")))]
    {
        let _ = (config, input, INPUT_MAGIC, INPUT_LIMIT, guest_result);
        Err("the Firecracker runner requires a Linux x86_64 KVM host".into())
    }
}

fn main() -> ExitCode {
    let Some(invocation) = flags(std::env::args_os().skip(1)) else {
        eprintln!("usage: evolver-sandbox run --config /trusted/operator.json --input /spool/candidate.tar\n       evolver-sandbox snapshot-prepare --config /trusted/operator.json");
        return ExitCode::from(2);
    };
    let (config, input) = match invocation {
        Invocation::Run(config, input) => (config, input),
        Invocation::Prepare(config) => return prepare_snapshot(config),
    };
    let start = Instant::now();
    let result = run(config, input);
    let exit = if result.is_ok() { 0 } else { 1 };
    let result = result.unwrap_or_else(|error| GuestResult {
        status: "error".into(),
        exit_code: None,
        output: None,
        output_truncated: false,
        error: Some(error),
    });
    let report = Report {
        status: result.status,
        exit_code: result.exit_code,
        duration_ms: start.elapsed().as_millis().min(u64::MAX as u128) as u64,
        output: result.output,
        output_truncated: result.output_truncated,
        error: result.error,
    };
    let mut stdout = io::stdout().lock();
    if serde_json::to_writer(&mut stdout, &report).is_err() || writeln!(stdout).is_err() {
        return ExitCode::FAILURE;
    }
    ExitCode::from(exit)
}

fn prepare_snapshot(config: PathBuf) -> ExitCode {
    #[cfg(all(target_os = "linux", target_arch = "x86_64"))]
    let result = linux::prepare(&config);
    #[cfg(not(all(target_os = "linux", target_arch = "x86_64")))]
    let result: Result<(), String> = {
        let _ = config;
        Err("Firecracker snapshot preparation requires a Linux x86_64 KVM host".into())
    };
    match result {
        Ok(()) => {
            println!(r#"{{"status":"prepared","phase":"S0","single_use":true}}"#);
            ExitCode::SUCCESS
        }
        Err(error) => {
            eprintln!("prepare S0 snapshot: {error}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn result_disk(payload: &[u8]) -> Vec<u8> {
        let mut disk = vec![0; RESULT_SIZE];
        disk[..8].copy_from_slice(RESULT_MAGIC);
        disk[8..16].copy_from_slice(&(payload.len() as u64).to_be_bytes());
        disk[16..16 + payload.len()].copy_from_slice(payload);
        disk
    }

    #[test]
    fn stdout_is_preserved_and_exit_code_is_checked() {
        let passed = result_disk(
            br#"{"status":"passed","exit_code":0,"output":"{ \"n\": 1 }\n","output_truncated":false}"#,
        );
        let result = guest_result(&passed).unwrap();
        assert_eq!(result.output.unwrap(), "{ \"n\": 1 }\n");
        assert!(!result.output_truncated);
        let mismatch = result_disk(br#"{"status":"passed","exit_code":3,"output":""}"#);
        assert!(guest_result(&mismatch).is_err());
    }

    #[test]
    fn malformed_or_unknown_guest_protocol_is_rejected() {
        assert!(guest_result(&vec![0; RESULT_SIZE]).is_err());
        assert!(guest_result(&result_disk(
            br#"{"status":"passed","exit_code":0,"output":"","extra":true}"#
        )).is_err());
        let mut disk = result_disk(b"{}");
        disk[8..16].copy_from_slice(&u64::MAX.to_be_bytes());
        assert!(guest_result(&disk).is_err());
    }
}
