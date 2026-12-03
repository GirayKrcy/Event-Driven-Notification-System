$ErrorActionPreference = "Stop"
$unformatted = gofmt -l .
if ($unformatted) { Write-Host "Unformatted files:`n$unformatted"; exit 1 }
go vet ./...        ; if ($LASTEXITCODE) { exit 1 }
go build ./...      ; if ($LASTEXITCODE) { exit 1 }
go test ./...       ; if ($LASTEXITCODE) { exit 1 }
golangci-lint run   ; if ($LASTEXITCODE) { exit 1 }
Write-Host "All checks passed" -ForegroundColor Green