# SPDX-License-Identifier: Apache-2.0
param(
    [string]$Mode = "none",
    [string]$Version = "",
    [string]$FilesDir = "$env:SystemRoot\Setup\Scripts\files",
    [string]$LogFn = ""
)
$ErrorActionPreference = "Continue"

function Write-DriverLog([string]$Text) {
    if ($LogFn -and ($LogFn -ne "Write-DriverLog") -and (Get-Command $LogFn -ErrorAction SilentlyContinue)) {
        & $LogFn $Text
    } else {
        Write-Output ("[vmfe-driver] " + $Text)
    }
}

function Download-Fast([string]$Url, [string]$OutFile) {
    $curl = Get-Command curl.exe -ErrorAction SilentlyContinue
    if ($curl) {
        & curl.exe -fsSL --retry 3 --connect-timeout 20 -o $OutFile $Url
        if ($LASTEXITCODE -eq 0 -and (Test-Path $OutFile) -and ((Get-Item $OutFile).Length -gt 1048576)) {
            return $true
        }
        Remove-Item -Force -ErrorAction SilentlyContinue $OutFile
    }
    try {
        $ProgressPreference = "SilentlyContinue"
        Invoke-WebRequest -Uri $Url -OutFile $OutFile -UseBasicParsing
        return (Test-Path $OutFile) -and ((Get-Item $OutFile).Length -gt 1048576)
    } catch {
        Write-DriverLog ("download failed for " + $Url + ": " + $_.Exception.Message)
        return $false
    }
}

switch ($Mode.ToLower()) {
    "none" {
        Write-DriverLog "guest driver none: leaving default Windows display adapter"
    }
    "nouveau" {
        Write-DriverLog "nouveau is a Linux-only driver; skipping on Windows"
    }
    "nvdriver" {
        Write-DriverLog "nvdriver is the Linux Rust driver; use nvdriver-windows on Windows"
    }
    "nvdriver-windows" {
        Write-DriverLog "installing nvdriver-windows (clean-room Rust WDDM driver)"
        try { & bcdedit /set testsigning on | Out-Null } catch { Write-DriverLog "could not enable testsigning" }
        $msi = Join-Path $FilesDir "nvdriver-windows.msi"
        if (-not (Test-Path $msi)) {
            $api = "https://api.github.com/repos/nvdriver/nvdriver-windows/releases/latest"
            try {
                $rel = Invoke-WebRequest -Uri $api -UseBasicParsing -Headers @{ "User-Agent" = "vmfe" } | ConvertFrom-Json
                $asset = $rel.assets | Where-Object { $_.name -like "*.msi" } | Select-Object -First 1
                if ($asset) {
                    $msi = Join-Path $env:TEMP $asset.name
                    Download-Fast $asset.browser_download_url $msi | Out-Null
                }
            } catch { Write-DriverLog ("nvdriver-windows lookup failed: " + $_.Exception.Message) }
        }
        if (Test-Path $msi) {
            Start-Process msiexec.exe -ArgumentList "/i `"$msi`" /qn /norestart" -Wait
            Write-DriverLog "nvdriver-windows MSI installed (reboot required to activate)"
        } else {
            Write-DriverLog "nvdriver-windows MSI not available"
        }
    }
    default {
        # Covers "nvidia", "nvidia-windows", and "auto" when an NVIDIA GPU is attached.
        $smi = Get-Command nvidia-smi.exe -ErrorAction SilentlyContinue
        if ($smi) {
            Write-DriverLog "NVIDIA Windows driver already installed ($($smi.Source))"
            break
        }
        $ver = if ($Version) { $Version } else { "572.83" }
        $exe = ""
        foreach ($cand in @(
            (Join-Path $FilesDir "nvidia-driver.exe"),
            "C:\vmfe\nvidia-driver.exe",
            (Join-Path $env:TEMP "nvidia-$ver.exe")
        )) {
            if ((Test-Path $cand) -and ((Get-Item $cand).Length -gt 50000000)) {
                $exe = $cand
                break
            }
        }
        if (-not $exe) {
            $dst = Join-Path $env:TEMP "nvidia-$ver.exe"
            $urls = @(
                "https://us.download.nvidia.com/Windows/$ver/$ver-desktop-win10-win11-64bit-international-dch-whql.exe",
                "https://us.download.nvidia.com/Windows/$ver/$ver-desktop-win10-win11-64bit-international-whql.exe"
            )
            foreach ($u in $urls) {
                Write-DriverLog "downloading NVIDIA WHQL $ver from $u"
                if (Download-Fast $u $dst) {
                    $exe = $dst
                    break
                }
            }
        }
        if ($exe -and (Test-Path $exe)) {
            Write-DriverLog "extracting NVIDIA WHQL $ver package ($exe)..."
            $extDir = Join-Path $env:TEMP "nv-extract-$ver"
            Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $extDir
            # Trigger SFX extraction (-s -noreboot extracts to C:\NVIDIA\DisplayDriver\<ver>\...)
            $p = Start-Process -FilePath $exe -ArgumentList "-s","-noreboot" -PassThru
            $inf = $null
            for ($i = 0; $i -lt 120; $i++) {
                $inf = Get-ChildItem "C:\NVIDIA" -Recurse -Filter "nv_disp*.inf" -ErrorAction SilentlyContinue | Select-Object -First 1
                $hasSys = $inf -and ((Test-Path (Join-Path $inf.DirectoryName "nvlddmkm.sy_")) -or (Test-Path (Join-Path $inf.DirectoryName "nvlddmkm.sys")))
                $hasGsp = $inf -and ((Test-Path (Join-Path $inf.DirectoryName "gsp_tu10x.bi_")) -or (Test-Path (Join-Path $inf.DirectoryName "gsp_tu10x.bin")))
                if ($hasSys -and $hasGsp) {
                    Start-Sleep -Seconds 3
                    break
                }
                if ($p.HasExited) { break }
                Start-Sleep -Seconds 2
            }
            if (-not $p.HasExited) {
                Stop-Process -Name "setup","nvidia-$ver" -Force -ErrorAction SilentlyContinue
            }
            # Configure WDDM TDR timeouts and MSI interrupts before driver start (required on vGSP)
            $gd = "HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers"
            if (-not (Test-Path $gd)) { New-Item -Path $gd -Force -ErrorAction SilentlyContinue | Out-Null }
            Set-ItemProperty -Path $gd -Name "TdrDelay" -Type DWord -Value 30 -ErrorAction SilentlyContinue
            Set-ItemProperty -Path $gd -Name "TdrDdiDelay" -Type DWord -Value 30 -ErrorAction SilentlyContinue
            # Disable HAGS (HwSchMode=1) for Windows 11 24H2/26H2 compatibility with open-iov-rs / vGSP
            Set-ItemProperty -Path $gd -Name "HwSchMode" -Type DWord -Value 1 -ErrorAction SilentlyContinue
            Get-ChildItem "HKLM:\SYSTEM\CurrentControlSet\Enum\PCI\VEN_10DE*" -ErrorAction SilentlyContinue | ForEach-Object {
                Get-ChildItem $_.PSPath -ErrorAction SilentlyContinue | ForEach-Object {
                    $msiKey = Join-Path $_.PSPath "Device Parameters\Interrupt Management\MessageSignaledInterruptProperties"
                    if (-not (Test-Path $msiKey)) { New-Item -Path $msiKey -Force -ErrorAction SilentlyContinue | Out-Null }
                    Set-ItemProperty -Path $msiKey -Name "MSISupported" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                    Set-ItemProperty -Path $msiKey -Name "MessageNumberLimit" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                }
            }
            if ($inf) {
                Write-DriverLog "installing WHQL Display.Driver ($($inf.FullName)) via pnputil with vGSP GSP-RM registry seeder..."
                # Stamp EnableGpuFirmware=1 + RMInstLoc=0xaaaaaaaa into the new Display Class\000X key BEFORE nvlddmkm.sys starts
                $seeder = Start-Job -ScriptBlock {
                    $base = "HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}"
                    $end = (Get-Date).AddSeconds(90)
                    while ((Get-Date) -lt $end) {
                        $paths = @("HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm")
                        foreach ($n in 0..9) { $paths += "$base\000$n" }
                        foreach ($k in $paths) {
                            if (Test-Path $k) {
                                $cur = (Get-ItemProperty $k -Name "EnableGpuFirmware" -ErrorAction SilentlyContinue).EnableGpuFirmware
                                if ($cur -ne 1) {
                                    Set-ItemProperty -Path $k -Name "EnableGpuFirmware" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "EnableGpuFirmwareLogs" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "RMGspFirmwareEnable" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "RMInstLoc" -Type DWord -Value 0xaaaaaaaa -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "RMInstLoc2" -Type DWord -Value 0xaaaaaaaa -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "RMInstLoc3" -Type DWord -Value 0xaaaaaaaa -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "RMInstLoc4" -Type DWord -Value 0xaaaaaaaa -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "RmForceGridDisplayless" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                                    Set-ItemProperty -Path $k -Name "GridSupportQuadro" -Type DWord -Value 1 -ErrorAction SilentlyContinue
                                }
                            }
                        }
                        Start-Sleep -Milliseconds 5
                    }
                }
                Start-Sleep -Milliseconds 250
                & pnputil /add-driver $inf.FullName /install
                Write-DriverLog ("pnputil exit=" + $LASTEXITCODE)
                Start-Sleep -Seconds 3
                Stop-Job $seeder -ErrorAction SilentlyContinue
                Remove-Job $seeder -Force -ErrorAction SilentlyContinue
            } else {
                Write-DriverLog ("NVIDIA installer exited=" + $p.ExitCode + " (no Display.Driver INF extracted)")
            }
            & pnputil /scan-devices | Out-Null
            # Prefer Looking Glass (host) with Direct3D 11 DXGI capture over native NVIDIA A083 display.
            $lgHostSetup = Get-ChildItem $FilesDir -Recurse -Filter "looking-glass-host-setup*.exe" -ErrorAction SilentlyContinue | Select-Object -First 1
            if ($lgHostSetup -and -not (Get-Service -Name "Looking Glass (host)" -ErrorAction SilentlyContinue)) {
                Write-DriverLog "installing Looking Glass (host) for NVIDIA A083 DXGI capture..."
                Start-Process -FilePath $lgHostSetup.FullName -ArgumentList "/S" -Wait -ErrorAction SilentlyContinue
            }
            $lgHostDir = "C:\Program Files\Looking Glass (host)"
            if (Test-Path $lgHostDir) {
                Stop-Service -Name "LGIddHelper" -Force -ErrorAction SilentlyContinue
                Set-Service -Name "LGIddHelper" -StartupType Disabled -ErrorAction SilentlyContinue
                Get-PnpDevice | Where-Object { $_.InstanceId -like "ROOT\DISPLAY\*" -and $_.FriendlyName -like "*Looking Glass*" } |
                    Disable-PnpDevice -Confirm:$false -ErrorAction SilentlyContinue
                Set-Content -Path (Join-Path $lgHostDir "looking-glass-host.ini") -Value "[app]`r`ncapture=DXGI`r`n" -Encoding ASCII -ErrorAction SilentlyContinue
                Restart-Service -Name "Looking Glass (host)" -Force -ErrorAction SilentlyContinue
            }
            if ($exe.StartsWith($env:TEMP)) {
                Remove-Item -Force -ErrorAction SilentlyContinue $exe
            }
            Remove-Item -Recurse -Force -ErrorAction SilentlyContinue "C:\NVIDIA",$extDir
        } else {
            Write-DriverLog "NVIDIA WHQL download failed; triggering PnP scan fallback"
            & pnputil /scan-devices | Out-Null
        }
    }
}
