Param(
    [string]$GoVersion,
    [string]$ScriptToExecute
)

# The script is a wrapper that downloads a specific version
# of go, adds it to the PATH and executes a script with that go
# version in the path.

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"

# Get the path to the system's temporary directory.
$tempPath = [System.IO.Path]::GetTempPath()

# Create a unique name for the new temporary folder.
$folderName = "go_" + (Get-Random)

# Join the temp path and the new folder name to create the full path.
$fullPath = Join-Path -Path $tempPath -ChildPath $folderName

# Store the current values of modified environment variables.
$oldPath = $env:Path
$oldGoRoot = [Environment]::GetEnvironmentVariable("GOROOT", "Process")
$oldGoToolchain = [Environment]::GetEnvironmentVariable("GOTOOLCHAIN", "Process")

# Use a try...finally block to ensure the temporary folder and env vars are cleaned up.
try {
    # Create the temporary folder.
    Write-Host "Creating temporary folder at: $fullPath"
    $newTempFolder = New-Item -ItemType Directory -Path $fullPath -Force

    # Download go
    $url = "https://go.dev/dl/$GoVersion.windows-amd64.zip"
    $destinationFile = Join-Path -Path $newTempFolder.FullName -ChildPath "go$GoVersion.windows-amd64.zip"
    Write-Host "Downloading go from: $url"
    Invoke-WebRequest -Uri $url -OutFile $destinationFile
    Write-Host "File downloaded to: $destinationFile"

    # Unzip the downloaded file.
    Write-Host "Unzipping the file..."
    Expand-Archive -Path $destinationFile -DestinationPath $newTempFolder.FullName -Force
    Write-Host "File unzipped successfully."

    # Patch Go crypto/tls to stop sending signature_algorithms_cert, fixing
    # TLS 1.3 handshakes with ML-DSA-only origins. Pin GOTOOLCHAIN=local so
    # Makefile uses this Go. Remove once Go includes the fix.
    # Refs: https://github.com/cloudflare/cloudflared/issues/1827
    #       https://github.com/golang/go/issues/81199
    $goRootPath = Join-Path -Path $fullPath -ChildPath "go"
    $patchVersion = $GoVersion -replace '^go', ''
    $patchPath = (Resolve-Path (Join-Path -Path $PSScriptRoot -ChildPath "..\..\patches\go-$patchVersion-tls-no-sig-algs-cert.patch")).Path
    Write-Host "Applying Go crypto/tls patch from: $patchPath"
    Push-Location $goRootPath
    try {
        git apply --ignore-whitespace --whitespace=nowarn $patchPath
        if ($LASTEXITCODE -ne 0) {
            throw "Failed to apply Go crypto/tls patch (exit code $LASTEXITCODE)"
        }
    } finally {
        Pop-Location
    }

    $env:GOROOT = $goRootPath
    $env:GOTOOLCHAIN = "local"

    # Define the go/bin path which is inside the temporary folder
    $goBinPath = Join-Path -Path $goRootPath -ChildPath "bin"

    # Add the go/bin path to the PATH environment variable.
    $env:Path = "$goBinPath;$($env:Path)"
    Write-Host "Added $goBinPath to the environment PATH."

    go env
    go version

    & $ScriptToExecute
} finally {
    # Cleanup: Restore environment variables and remove the temporary folder.
    Write-Host "Starting cleanup..."

    $env:Path = $oldPath
    if ($null -eq $oldGoRoot) {
        Remove-Item Env:GOROOT -ErrorAction SilentlyContinue
    } else {
        $env:GOROOT = $oldGoRoot
    }
    if ($null -eq $oldGoToolchain) {
        Remove-Item Env:GOTOOLCHAIN -ErrorAction SilentlyContinue
    } else {
        $env:GOTOOLCHAIN = $oldGoToolchain
    }
    Write-Host "Reverted changes in the environment variables."

    # Remove the temporary folder and its contents.
    if (Test-Path -Path $fullPath) {
        Remove-Item -Path $fullPath -Recurse -Force
        Write-Host "Temporary folder and its contents have been removed."
    } else {
        Write-Host "Temporary folder does not exist, no cleanup needed."
    }
}
