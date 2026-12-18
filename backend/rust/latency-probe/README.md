# Rust latency probe

This binary is an opt-in development candidate. Do not replace the Go probe installer: the Rust agent handles the ICMP/TCP targets, heartbeat and durable report batches, but does not yet implement the separate website HTTPS, URLTest selection or reference download tasks.

For the carrier cloud-speed workflow it reads the same authenticated targets API (including the server's 1800 s interval); candidate admission and speed validation remain server-side. A missing or unbindable physical interface is not reported as a remote failure.

## Local verification

Run `cargo test --manifest-path backend/rust/Cargo.toml -p latency-probe --locked` from the repository root. The Windows test suite checks a real ICMP loopback reply and a mock control endpoint: targets, successful 5000-result batch, one-result retry after a 503, and unchanged retry ID.

Run `cargo test --manifest-path backend/rust/Cargo.toml -p latency-probe --locked benchmark_native_icmp_against_process -- --ignored --nocapture` on Windows to compare the old Rust process-per-address ICMP to native Windows echo. It uses only loopback, the same 128 requests and 8 workers per trial, one warm-up per implementation, then five alternating trials. Local development measurements were 5600.696 ms and 12.311 ms respectively (median batch time). A separate same-machine check of the existing Go Win32 echo routine returned 11.098 ms median on this load; this benchmark does not show Rust outperforming Go or predict WAN latency.
