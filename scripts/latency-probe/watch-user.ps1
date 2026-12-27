# Per-user fallback when the Windows Task Scheduler is unavailable.
$ErrorActionPreference = 'Stop'
$exe = Join-Path $PSScriptRoot 'latency-probe.exe'
$config = Join-Path $PSScriptRoot 'config.json'
$log = Join-Path $PSScriptRoot 'supervisor.log'
$lock = Join-Path $PSScriptRoot 'supervisor.lock'
$core = Join-Path $PSScriptRoot 'sing-box.exe'
if (!$env:SING_BOX_BIN -and (Test-Path -LiteralPath $core -PathType Leaf)) { $env:SING_BOX_BIN = $core }
try { $handle = [IO.File]::Open($lock, 'OpenOrCreate', 'ReadWrite', 'None') }
catch [IO.IOException] { return }
try {
    while ((Test-Path $exe) -and (Test-Path $config)) {
        if (Get-Process -Name latency-probe -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe }) { return }
        try {
            $stderr = Join-Path $PSScriptRoot 'probe-live.log'
            if (Test-Path $stderr) { Copy-Item $stderr "$stderr.previous" -Force }
            $probe = Start-Process -FilePath $exe -WorkingDirectory $PSScriptRoot -ArgumentList ('-config "' + $config + '"') -RedirectStandardError $stderr -WindowStyle Hidden -PassThru
            # Retain the process handle so Windows PowerShell can read the exit code.
            $null = $probe.Handle
            Add-Content $log "$(Get-Date -Format o) started pid=$($probe.Id) supervisor=$PID"
            $probe.WaitForExit()
            $probe.Refresh()
            Add-Content $log "$(Get-Date -Format o) exited pid=$($probe.Id) code=$($probe.ExitCode)"
        } catch {
            Add-Content $log "$(Get-Date -Format o) $($_.Exception.Message)"
        }
        Start-Sleep -Seconds 60
    }
} finally { $handle.Dispose() }
