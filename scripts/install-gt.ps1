# Gemini Terminal (gt) CLI Windows PowerShell Installer
# Usage:
#   irm "http://<hub-host>:8000/install.ps1" | iex

$ErrorActionPreference = 'Stop'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$InjectedHubUrl = ''
$InjectedGtRepo = 'Tonyogo/gt-hub'
$InjectedGtVersion = 'latest'

$GtRepo = if ($env:GT_REPO) { $env:GT_REPO } else { $InjectedGtRepo }
$GtVersion = if ($env:GT_VERSION) { $env:GT_VERSION } else { $InjectedGtVersion }
$GtInstallDir = if ($env:GT_INSTALL_DIR) { $env:GT_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'gt\bin' }
$GtDownloadUrl = $env:GT_DOWNLOAD_URL
$GtSha256 = $env:GT_SHA256

$HubUrl = if ($InjectedHubUrl) { $InjectedHubUrl } elseif ($env:GT_SERVER_URL) { $env:GT_SERVER_URL } else { '' }
if ($HubUrl) {
  $HubUrl = $HubUrl.TrimEnd('/')
}

Write-Host '=== Installing Gemini Terminal CLI (gt) ===' -ForegroundColor Cyan

# Check Windows 64-bit architecture (x64 or ARM64)
$Is64Bit = [Environment]::Is64BitOperatingSystem
$ProcArch = $env:PROCESSOR_ARCHITECTURE
if (-not $Is64Bit) {
  throw "Unsupported 32-bit Windows architecture ($ProcArch). Only 64-bit win32-x64 and win32-arm64 binaries are supported."
}

$Platform = if ($ProcArch -eq 'ARM64') { 'win32-arm64' } else { 'win32-x64' }
$TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("gt-install-" + [System.Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null

try {
  $TempExe = $null

  if ($GtDownloadUrl) {
    Write-Host "Downloading gt CLI from $GtDownloadUrl..." -ForegroundColor Cyan
    $IsZip = $GtDownloadUrl.ToLowerInvariant().EndsWith('.zip')
    $PayloadPath = Join-Path $TempDir ($(if ($IsZip) { 'gt.zip' } else { 'gt.exe' }))
    Invoke-WebRequest -Uri $GtDownloadUrl -OutFile $PayloadPath -UseBasicParsing

    if ($GtSha256) {
      $ActualHash = (Get-FileHash -Algorithm SHA256 -Path $PayloadPath).Hash.ToLowerInvariant()
      if ($ActualHash -ne $GtSha256.ToLowerInvariant()) {
        throw "SHA-256 verification failed! Expected $GtSha256, got $ActualHash"
      }
      Write-Host "Verified SHA-256 checksum ($ActualHash)" -ForegroundColor Green
    }

    if ($IsZip) {
      $UnpackDir = Join-Path $TempDir 'unpack'
      Expand-Archive -Path $PayloadPath -DestinationPath $UnpackDir -Force
      $FoundExe = Get-ChildItem -Path $UnpackDir -Filter 'gt.exe' -Recurse | Select-Object -First 1
      if (-not $FoundExe) {
        throw 'Could not locate gt.exe inside downloaded zip archive.'
      }
      $TempExe = $FoundExe.FullName
    } else {
      $TempExe = $PayloadPath
    }
  } else {
    # Resolve target tag
    $Tag = $null
    if ($GtVersion -eq 'latest') {
      if ($HubUrl) {
        try {
          $Manifest = Invoke-RestMethod -Uri "$HubUrl/gt/latest" -UseBasicParsing
          if ($Manifest -and $Manifest.tag) {
            $Tag = [string]$Manifest.tag
          }
        } catch {
          Write-Host '[Warning] Failed to query Hub /gt/latest, falling back to GitHub Releases...' -ForegroundColor Yellow
        }
      }
      if (-not $Tag) {
        $GhRelease = Invoke-RestMethod -Uri "https://api.github.com/repos/$GtRepo/releases/latest" -UseBasicParsing -Headers @{ 'User-Agent' = 'gt-installer' }
        $Tag = [string]$GhRelease.tag_name
      }
    } else {
      $Tag = if ($GtVersion.StartsWith('v')) { $GtVersion } else { "v$GtVersion" }
    }

    if (-not $Tag) {
      throw 'Failed to resolve release tag from Hub or GitHub.'
    }

    $Version = $Tag.TrimStart('v')
    $Asset = "gt-$Version-$Platform.zip"
    $SumsPath = Join-Path $TempDir 'SHA256SUMS.txt'
    $AssetPath = Join-Path $TempDir $Asset

    # Download SHA256SUMS.txt (Hub-first, GitHub fallback)
    $SumsDownloaded = $false
    if ($HubUrl) {
      try {
        Invoke-WebRequest -Uri "$HubUrl/gt/releases/$Tag/SHA256SUMS.txt" -OutFile $SumsPath -UseBasicParsing
        $SumsDownloaded = $true
      } catch {
        Write-Host '[Warning] Hub SHA256SUMS.txt download failed, falling back to GitHub...' -ForegroundColor Yellow
      }
    }
    if (-not $SumsDownloaded) {
      Invoke-WebRequest -Uri "https://github.com/$GtRepo/releases/download/$Tag/SHA256SUMS.txt" -OutFile $SumsPath -UseBasicParsing
    }

    # Parse expected SHA-256
    $ExpectedHash = $null
    foreach ($Line in (Get-Content -Path $SumsPath)) {
      if ($Line -match '^\s*([a-fA-F0-9]{64})\s+\*?\.?/?(.+?)\s*$') {
        $EntryName = $Matches[2].Trim()
        if ($EntryName -eq $Asset -or [System.IO.Path]::GetFileName($EntryName) -eq $Asset) {
          $ExpectedHash = $Matches[1].ToLowerInvariant()
          break
        }
      }
    }
    if (-not $ExpectedHash) {
      throw "Missing SHA-256 checksum entry for $Asset in SHA256SUMS.txt."
    }

    # Download archive (Hub-first, GitHub fallback)
    $AssetDownloaded = $false
    if ($HubUrl) {
      try {
        Write-Host "Downloading $Asset from Hub ($HubUrl)..." -ForegroundColor Cyan
        Invoke-WebRequest -Uri "$HubUrl/gt/releases/$Tag/$Asset" -OutFile $AssetPath -UseBasicParsing
        $AssetDownloaded = $true
      } catch {
        Write-Host "[Warning] Hub download failed for $Asset, falling back to GitHub..." -ForegroundColor Yellow
      }
    }
    if (-not $AssetDownloaded) {
      Write-Host "Downloading $Asset from GitHub Releases..." -ForegroundColor Cyan
      Invoke-WebRequest -Uri "https://github.com/$GtRepo/releases/download/$Tag/$Asset" -OutFile $AssetPath -UseBasicParsing
    }

    $ActualHash = (Get-FileHash -Algorithm SHA256 -Path $AssetPath).Hash.ToLowerInvariant()
    if ($ActualHash -ne $ExpectedHash) {
      throw "SHA-256 verification failed for $Asset! Expected $ExpectedHash, got $ActualHash"
    }
    Write-Host "Verified SHA-256 checksum ($ActualHash)" -ForegroundColor Green

    $UnpackDir = Join-Path $TempDir 'unpack'
    Expand-Archive -Path $AssetPath -DestinationPath $UnpackDir -Force
    $FoundExe = Get-ChildItem -Path $UnpackDir -Filter 'gt.exe' -Recurse | Select-Object -First 1
    if (-not $FoundExe) {
      throw "Could not locate gt.exe inside $Asset."
    }
    $TempExe = $FoundExe.FullName
  }

  # Smoke test extracted executable
  & $TempExe -v | Out-Null
  if ($LASTEXITCODE -ne 0) {
    throw "Downloaded gt.exe failed self-check (exit code $LASTEXITCODE)."
  }

  New-Item -ItemType Directory -Path $GtInstallDir -Force | Out-Null
  $TargetExe = Join-Path $GtInstallDir 'gt.exe'

  # Stop running agent daemon to release Windows file lock before replacing gt.exe
  $WasRunning = $false
  if (Test-Path $TargetExe) {
    try {
      $StatusOut = & $TargetExe agent status 2>$null | Out-String
      if ($StatusOut -match 'Status\s+:\s+Running') {
        $WasRunning = $true
        Write-Host '[Notice] Detected active agent daemon. Stopping temporarily for binary replacement...' -ForegroundColor Yellow
        & $TargetExe agent stop 2>$null | Out-Null
        Start-Sleep -Milliseconds 500
      }
    } catch {
      # Ignore status probe errors
    }
  }

  Move-Item -Path $TempExe -Destination $TargetExe -Force
  Write-Host "Successfully installed gt CLI to $TargetExe" -ForegroundColor Green

  & $TargetExe -v

  if ($WasRunning) {
    Write-Host '[Notice] Restarting agent daemon with updated binary...' -ForegroundColor Yellow
    & $TargetExe agent start 2>$null | Out-Null
  }

  # Deduplicated User PATH registration
  $CurrentUserPath = [Environment]::GetEnvironmentVariable('Path', 'User')
  $PathEntries = @()
  if ($CurrentUserPath) {
    $PathEntries = $CurrentUserPath -split ';' | Where-Object { $_ -and $_.Trim() -ne '' }
  }
  $NormalizedTarget = $GtInstallDir.TrimEnd('\')
  $AlreadyInUserPath = $false
  foreach ($Entry in $PathEntries) {
    if ($Entry.TrimEnd('\').Equals($NormalizedTarget, [System.StringComparison]::OrdinalIgnoreCase)) {
      $AlreadyInUserPath = $true
      break
    }
  }
  if (-not $AlreadyInUserPath) {
    $NewUserPath = (@($GtInstallDir) + $PathEntries) -join ';'
    [Environment]::SetEnvironmentVariable('Path', $NewUserPath, 'User')
    Write-Host "[Notice] Added $GtInstallDir to User PATH. Open a new terminal if 'gt' is not immediately recognized." -ForegroundColor Yellow
  }
  if (-not (($env:PATH -split ';') | Where-Object { $_.TrimEnd('\').Equals($NormalizedTarget, [System.StringComparison]::OrdinalIgnoreCase) })) {
    $env:PATH = "$GtInstallDir;$env:PATH"
  }

  $EffectiveHubUrl = if ($HubUrl) { $HubUrl } else { 'http://<hub-host>:8000' }
  Write-Host ''
  Write-Host 'Quickstart:' -ForegroundColor Green
  Write-Host '  1. Authenticate with your hub server:'
  Write-Host "     gt auth login `"$EffectiveHubUrl`" <your-admin-key>"
  Write-Host ''
  Write-Host '  2. Set node name and start host agent daemon (background):'
  Write-Host '     gt agent name <node-name>'
  Write-Host '     gt agent start'
  Write-Host ''
  Write-Host '  3. Check agent status & logs:'
  Write-Host '     gt agent status'
  Write-Host '     gt agent logs -f'
  Write-Host ''
  Write-Host '  4. List remote agent nodes:'
  Write-Host '     gt nodes'
  Write-Host '     gt ps'
  Write-Host ''
  Write-Host '  5. Execute commands remotely:'
  Write-Host '     gt exec <node> uptime'
  Write-Host ''
} finally {
  if (Test-Path $TempDir) {
    Remove-Item -Path $TempDir -Recurse -Force -ErrorAction SilentlyContinue
  }
}
