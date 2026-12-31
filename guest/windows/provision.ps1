# SPDX-License-Identifier: Apache-2.0
param([string]$FilesDir = "")
if (-not $FilesDir) { $FilesDir = if ($PSScriptRoot) { Join-Path $PSScriptRoot "files" } else { "$env:SystemRoot\Setup\Scripts\files" } }
# vmfe Windows guest provisioning (runs from OEM ISO FirstLogonCommands).
$ErrorActionPreference = "Continue"
$VmfeDir = "C:\ProgramData\vmfe"
New-Item -ItemType Directory -Force -Path $VmfeDir | Out-Null
if ((Test-Path "$VmfeDir\provision.status") -and ((Get-Content "$VmfeDir\provision.status" -Raw).Trim() -eq "ok")) { exit 0 }
Start-Transcript -Path "$VmfeDir\provision.log" -Append | Out-Null
function Write-Status([string]$T) { Set-Content -Path "$VmfeDir\provision.status" -Value $T -Encoding ASCII }
function Log([string]$T) { Write-Output ("[vmfe-provision] " + $T) }
Write-Status "failed:starting"
try {
    $c = @{}
    if (Test-Path "$FilesDir\vmfe-env.json") {
        $j = Get-Content -Raw -Path "$FilesDir\vmfe-env.json" | ConvertFrom-Json
        foreach ($p in $j.PSObject.Properties) { $c[$p.Name] = $p.Value }
    }
    $User = if ($c.username) { $c.username } else { $env:USERNAME }
    $Driver = if ($c.driver) { $c.driver } else { "none" }
    $DriverVersion = if ($c.driver_version) { $c.driver_version } else { "" }
    $ShareTag = if ($c.share_tag) { $c.share_tag } else { "vmfe" }
    $ShareTarget = if ($c.share_target) { $c.share_target } else { "C:\vmfe" }
    Log "driver=$Driver version=$DriverVersion user=$User share=${ShareTag}:$ShareTarget"

    # 1. Install virtio-win guest tools (vioserial, NetKVM, qemu-ga, viofs, viostor).
    $vgu = $null
    foreach ($d in (Get-CimInstance Win32_LogicalDisk | Where-Object { $_.DriveType -eq 5 -or $_.DriveType -eq 3 } | ForEach-Object { $_.DeviceID + "\" })) {
        $cand = Join-Path $d "virtio-win-guest-tools.exe"
        if (Test-Path $cand) { $vgu = $cand; break }
    }
    if ($vgu) { Log "installing virtio-win guest tools"; Start-Process -FilePath $vgu -ArgumentList "/install /passive /norestart" -Wait }
    else { Log "virtio-win-guest-tools.exe not found on attached media" }

    # 2. Install and register vmfe-guest.exe early so host wait/monitoring can connect.
    $agentDst = "$VmfeDir\vmfe-guest.exe"; $agentSrc = "$FilesDir\vmfe-guest.exe"
    if (Test-Path $agentSrc) {
        if (-not ((Test-Path $agentDst) -and (Get-Process -Name "vmfe-guest" -ErrorAction SilentlyContinue))) {
            Copy-Item -Path $agentSrc -Destination $agentDst -Force
        }
        $a = New-ScheduledTaskAction -Execute $agentDst
        $t = New-ScheduledTaskTrigger -AtLogOn -User $User
        $p = New-ScheduledTaskPrincipal -UserId $User -LogonType Interactive -RunLevel Highest
        $s = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit (New-TimeSpan -Days 0)
        Register-ScheduledTask -TaskName "VmfeGuest" -Action $a -Trigger $t -Principal $p -Settings $s -Force | Out-Null
        $fbAction = New-ScheduledTaskAction -Execute "powershell.exe" -Argument "-NoProfile -WindowStyle Hidden -Command `"Start-Sleep 25; if (-not (Get-Process -Name 'vmfe-guest' -ErrorAction SilentlyContinue)) { Start-Process -FilePath '$agentDst' -WindowStyle Hidden }`""
        $fbTrigger = New-ScheduledTaskTrigger -AtStartup
        $fbPrincipal = New-ScheduledTaskPrincipal -UserId "SYSTEM" -LogonType ServiceAccount -RunLevel Highest
        Register-ScheduledTask -TaskName "VmfeGuestBootFallback" -Action $fbAction -Trigger $fbTrigger -Principal $fbPrincipal -Settings $s -Force | Out-Null
        if (-not (Get-Process -Name "vmfe-guest" -ErrorAction SilentlyContinue)) {
            Start-Process -FilePath $agentDst -WindowStyle Hidden
        }
        Log "registered and started VmfeGuest logon task for $User"
    } else { Log "warning: vmfe-guest.exe not staged" }

    # 3. Install WinFsp and configure VirtioFsSvc (HKLM:\SOFTWARE\VirtIO-FS).
    $winfsp = "$FilesDir\winfsp.msi"
    if (-not (Test-Path $winfsp)) {
        $dl = Join-Path $env:TEMP "winfsp.msi"
        try {
            Invoke-WebRequest -Uri "https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-2.2.26323.msi" -OutFile $dl -UseBasicParsing
            $winfsp = $dl
        } catch { Log ("WinFsp download failed: " + $_.Exception.Message) }
    }
    if (Test-Path $winfsp) { Log "installing WinFsp"; Start-Process msiexec.exe -ArgumentList "/i `"$winfsp`" /qn /norestart" -Wait }
    if (Get-Service -Name VirtioFsSvc -ErrorAction SilentlyContinue) {
        Stop-Service VirtioFsSvc -Force -ErrorAction SilentlyContinue
    }
    if (Test-Path $ShareTarget) { Remove-Item $ShareTarget -Force -ErrorAction SilentlyContinue }
    foreach ($viofsKey in @("HKLM:\SOFTWARE\VirtIO-FS", "HKLM:\SOFTWARE\Virtio-Win\VIOFS")) {
        New-Item -Path $viofsKey -Force | Out-Null
        Set-ItemProperty -Path $viofsKey -Name MountPoint -Value $ShareTarget
        Set-ItemProperty -Path $viofsKey -Name Tag -Value $ShareTag
    }
    if (Get-Service -Name VirtioFsSvc -ErrorAction SilentlyContinue) {
        sc.exe config VirtioFsSvc start= auto | Out-Null
        Start-Service VirtioFsSvc -ErrorAction SilentlyContinue
        Start-Sleep 2
        Log ("VirtioFsSvc mounted " + $ShareTarget + " exists=" + (Test-Path $ShareTarget))
    }

    # 4. Install Looking Glass B8 IDD (with IVSHMEM driver) or B7 host fallback.
    $lgZip = "$FilesDir\looking-glass-host.zip"; $lgDir = "C:\Program Files\Looking Glass"
    $iddSetup = "$FilesDir\looking-glass-idd-setup.exe"
    $iddDir = "C:\Program Files\Looking Glass (IDD)"
    if (Test-Path $iddSetup) {
        Log "installing Looking Glass IDD (with IVSHMEM driver)"
        Start-Process -FilePath $iddSetup -ArgumentList "/S","/ivshmem" -Wait
        foreach ($cat in @("$iddDir\lgidd.cat", "$iddDir\LGInput.cat")) {
            if (Test-Path $cat) {
                $sig = Get-AuthenticodeSignature $cat
                if ($sig.Status -eq "Valid" -and $sig.SignerCertificate) {
                    $store = New-Object System.Security.Cryptography.X509Certificates.X509Store("TrustedPublisher", "LocalMachine")
                    $store.Open("ReadWrite"); $store.Add($sig.SignerCertificate); $store.Close()
                }
            }
        }
        $iddInstall = Join-Path $iddDir "LGIddInstall.exe"
        if (Test-Path $iddInstall) {
            Log "running LGIddInstall.exe install LGIdd LGInput"
            $pIdd = Start-Process -FilePath $iddInstall -ArgumentList "install","LGIdd","LGInput" -Wait -PassThru -NoNewWindow
            Log ("LGIddInstall exit=" + $pIdd.ExitCode)
        }
    } elseif (Test-Path $lgZip) {
        New-Item -ItemType Directory -Force -Path $lgDir | Out-Null
        Expand-Archive -Path $lgZip -DestinationPath $lgDir -Force
        $lgSetup = Join-Path $lgDir "looking-glass-host-setup.exe"
        if (Test-Path $lgSetup) { Log "installing Looking Glass host"; Start-Process -FilePath $lgSetup -ArgumentList "/S" -Wait }
        elseif (Test-Path (Join-Path $lgDir "looking-glass-host.exe")) {
            $a = New-ScheduledTaskAction -Execute (Join-Path $lgDir "looking-glass-host.exe")
            $t = New-ScheduledTaskTrigger -AtLogOn -User $User
            $p = New-ScheduledTaskPrincipal -UserId $User -LogonType Interactive -RunLevel Highest
            Register-ScheduledTask -TaskName "VmfeLookingGlass" -Action $a -Trigger $t -Principal $p -Force | Out-Null
        }
    } else { Log "no prebuilt Looking Glass host archive staged" }

    # 5. Disable display/standby/hibernation timeouts and boot-recovery stalls after hard stops.
    powercfg /h off 2>$null
    bcdedit /set "{default}" bootstatuspolicy ignoreallfailures 2>$null | Out-Null
    bcdedit /set "{default}" recoveryenabled No 2>$null | Out-Null
    foreach ($k in @("monitor-timeout-ac","monitor-timeout-dc","standby-timeout-ac","standby-timeout-dc","hibernate-timeout-ac","hibernate-timeout-dc","disk-timeout-ac","disk-timeout-dc")) { powercfg /change $k 0 }

    # 6. Enable OpenSSH Server with a bounded timeout so Windows Update never stalls provisioning.
    try {
        $sshdSvc = Get-Service -Name sshd -ErrorAction SilentlyContinue
        if (-not $sshdSvc) {
            Log "installing OpenSSH.Server capability (bounded 45s)"
            $job = Start-Job -ScriptBlock { Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0 | Out-Null }
            if (-not (Wait-Job $job -Timeout 45)) {
                Log "OpenSSH capability install timed out; continuing provisioning"
                Stop-Job $job -ErrorAction SilentlyContinue
            }
            Remove-Job $job -Force -ErrorAction SilentlyContinue
        }
        if (Get-Service -Name sshd -ErrorAction SilentlyContinue) {
            Set-Service -Name sshd -StartupType Automatic -ErrorAction SilentlyContinue
            Start-Service -Name sshd -ErrorAction SilentlyContinue
            if (-not (Get-NetFirewallRule -Name "OpenSSH-Server-In-TCP" -ErrorAction SilentlyContinue)) {
                New-NetFirewallRule -Name "OpenSSH-Server-In-TCP" -DisplayName "OpenSSH Server (sshd)" -Enabled True -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22 | Out-Null
            }
            Log "OpenSSH Server enabled"
        }
    } catch { Log ("OpenSSH setup skipped: " + $_.Exception.Message) }

    # 7. Install requested guest GPU driver.
    $installer = if ($PSScriptRoot -and (Test-Path (Join-Path $PSScriptRoot "install-driver.ps1"))) {
        Join-Path $PSScriptRoot "install-driver.ps1"
    } else {
        "$env:SystemRoot\Setup\Scripts\install-driver.ps1"
    }
    if (Test-Path $installer) { Log "running install-driver.ps1 -Mode $Driver"; & $installer -Mode $Driver -Version $DriverVersion -FilesDir $FilesDir -LogFn "Log" }
    else { Log "install-driver.ps1 missing" }

    Write-Status "ok"
    if ((Test-Path $agentDst) -and (-not (Get-Process -Name "vmfe-guest" -ErrorAction SilentlyContinue))) {
        Start-Process -FilePath $agentDst -WindowStyle Hidden
    }
    Log "provisioning complete"
} catch {
    Log ("ERROR: " + $_.Exception.Message)
    Write-Status ("failed:" + $_.Exception.Message)
    exit 1
} finally {
    Stop-Transcript | Out-Null
}
