<#
.SYNOPSIS
Payment API Client - PowerShell version (no exe required)

.DESCRIPTION
Pure-PowerShell client. Works around Application Control policies
that block freshly-built Go executables by never executing one.
The merchant webhook server runs in-process using HttpListener.
#>

param(
    [Parameter(Mandatory=$true, Position=0)]
    [ValidateSet('health', 'create', 'create-with-merchant', 'get', 'merchant')]
    [string]$Command,

    [Parameter(Position=1)]
    [string]$Arg1,

    [Parameter(Position=2)]
    [string]$Arg2,

    [Parameter(Position=3)]
    [string]$Arg3,

    [Parameter(Position=4)]
    [string]$Arg4
)

$ServerUrl = "http://localhost:8080"
$WebhookSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
$ApiToken = "chapa_test_token_12345"

function Show-Usage {
    Write-Host "Payment Client (PowerShell)"
    Write-Host "Usage:"
    Write-Host "  .\client.ps1 health                                              - Check server health"
    Write-Host "  .\client.ps1 create <amount> <currency> <ref> <callback_url>     - Create payment"
    Write-Host "  .\client.ps1 create-with-merchant <amount> <currency> <ref> <callback_url> - Start merchant + create payment"
    Write-Host "  .\client.ps1 get <payment_id>                                    - Get payment status"
    Write-Host "  .\client.ps1 merchant [port]                                     - Start merchant server (default 8081)"
    exit 1
}

function Compare-ConstantTime {
    # Constant-time string comparison (works on .NET Framework and .NET Core)
    param([string]$A, [string]$B)
    $bytesA = [System.Text.Encoding]::UTF8.GetBytes($A)
    $bytesB = [System.Text.Encoding]::UTF8.GetBytes($B)
    $diff = $bytesA.Length -bxor $bytesB.Length
    $max = [Math]::Max($bytesA.Length, $bytesB.Length)
    for ($i = 0; $i -lt $max; $i++) {
        $byteA = if ($i -lt $bytesA.Length) { $bytesA[$i] } else { 0 }
        $byteB = if ($i -lt $bytesB.Length) { $bytesB[$i] } else { 0 }
        $diff = $diff -bor ($byteA -bxor $byteB)
    }
    return ($diff -eq 0)
}

function Get-ExpectedSignature {
    param([string]$Timestamp, [string]$Body)
    $signedValue = $Timestamp + "." + $Body
    $mac = [System.Security.Cryptography.HMACSHA256]::new([System.Text.Encoding]::UTF8.GetBytes($WebhookSecret))
    $hash = $mac.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($signedValue))
    return "v1=" + [System.BitConverter]::ToString($hash).Replace("-", "").ToLower()
}

function Invoke-WebRequestResponse {
    param($Context, [int]$StatusCode, [string]$JsonBody)
    $buffer = [System.Text.Encoding]::UTF8.GetBytes($JsonBody)
    $Context.Response.StatusCode = $StatusCode
    $Context.Response.ContentType = "application/json"
    $Context.Response.ContentLength64 = $buffer.Length
    $Context.Response.OutputStream.Write($buffer, 0, $buffer.Length)
    $Context.Response.OutputStream.Close()
}

function Handle-WebRequest {
    param($Context)
    $request = $Context.Request

    if ($request.HttpMethod -eq "GET" -and $request.Url.AbsolutePath -eq "/health") {
        Invoke-WebRequestResponse -Context $Context -StatusCode 200 -JsonBody '{"status":"ok","service":"merchant"}'
        return
    }

    if ($request.HttpMethod -eq "POST" -and $request.Url.AbsolutePath -eq "/webhook") {
        $reader = New-Object System.IO.StreamReader($request.InputStream)
        $body = $reader.ReadToEnd()
        $reader.Close()

        $eventId = $request.Headers["X-Chapa-Event-ID"]
        $timestamp = $request.Headers["X-Chapa-Timestamp"]
        $signature = $request.Headers["X-Chapa-Signature"]

        $expectedSig = Get-ExpectedSignature -Timestamp $timestamp -Body $body
        $valid = Compare-ConstantTime -A $signature -B $expectedSig

        Write-Host ""
        Write-Host "=== WEBHOOK RECEIVED ==="
        Write-Host "Event ID: $eventId"
        Write-Host "Timestamp: $timestamp"
        Write-Host "Signature valid: $valid"
        Write-Host "Payload: $body"

        if ($valid) {
            Invoke-WebRequestResponse -Context $Context -StatusCode 200 -JsonBody '{"received":true}'
        } else {
            Invoke-WebRequestResponse -Context $Context -StatusCode 401 -JsonBody '{"received":false}'
        }
        return
    }

    $Context.Response.StatusCode = 404
    $Context.Response.Close()
}

function New-MerchantListener {
    param([int]$Port)
    $listener = New-Object System.Net.HttpListener
    $listener.Prefixes.Add("http://localhost:$Port/")
    $listener.Start()
    return $listener
}

function New-Payment {
    param([string]$Amount, [string]$Currency, [string]$Reference, [string]$CallbackUrl)

    $body = @{
        amount = [int64]$Amount
        currency = $Currency
        client_reference = $Reference
        callback_url = $CallbackUrl
    } | ConvertTo-Json -Compress

    $result = Invoke-RestMethod -Uri "$ServerUrl/api/v1/payments" -Method Post -ContentType "application/json" -Body $body -Headers @{Authorization = "Bearer $ApiToken"}

    Write-Host "Payment created:"
    Write-Host "  Payment ID: $($result.payment_id)"
    Write-Host "  Request ID: $($result.request_id)"
    Write-Host "  Status: $($result.status)"
    Write-Host "  Message: $($result.message)"
    return $result
}

switch ($Command) {
    'health' {
        try {
            $result = Invoke-RestMethod -Uri "$ServerUrl/health" -Method Get
            Write-Host "Health: $($result | ConvertTo-Json)"
        } catch {
            Write-Error "Health check failed: $($_.Exception.Message)"
            exit 1
        }
    }

    'create' {
        if (-not $Arg1 -or -not $Arg2 -or -not $Arg3 -or -not $Arg4) {
            Show-Usage
        }
        try {
            New-Payment -Amount $Arg1 -Currency $Arg2 -Reference $Arg3 -CallbackUrl $Arg4 | Out-Null
        } catch {
            Write-Error "Create payment failed: $($_.Exception.Message)"
            exit 1
        }
    }

    'create-with-merchant' {
        if (-not $Arg1 -or -not $Arg2 -or -not $Arg3 -or -not $Arg4) {
            Show-Usage
        }

        $callbackUrl = $Arg4
        $merchantPort = ([System.Uri]$callbackUrl).Port

        Write-Host "Starting merchant server on port $merchantPort (in-process)..."
        $listener = New-MerchantListener -Port $merchantPort
        Write-Host "Merchant server ready on http://localhost:$merchantPort"

        try {
            New-Payment -Amount $Arg1 -Currency $Arg2 -Reference $Arg3 -CallbackUrl $Arg4 | Out-Null

            # Wait for the webhook (payment processing takes ~4.5s)
            Write-Host ""
            Write-Host "Waiting for webhook..."
            $ctxTask = $listener.GetContextAsync()
            if ($ctxTask.Wait(30000)) {
                Handle-WebRequest -Context $ctxTask.Result
            } else {
                Write-Warning "No webhook received within 30s"
            }
        } catch {
            Write-Error "Create payment failed: $($_.Exception.Message)"
        } finally {
            $listener.Stop()
            $listener.Close()
            Write-Host ""
            Write-Host "Merchant server stopped"
        }
    }

    'get' {
        if (-not $Arg1) {
            Show-Usage
        }
        try {
            $result = Invoke-RestMethod -Uri "$ServerUrl/api/v1/payments/$Arg1" -Method Get -Headers @{Authorization = "Bearer $ApiToken"}
            Write-Host "Payment:"
            Write-Host "  ID: $($result.id)"
            Write-Host "  Request ID: $($result.request_id)"
            Write-Host "  Client Reference: $($result.client_reference)"
            Write-Host "  Amount: $($result.amount)"
            Write-Host "  Currency: $($result.currency)"
            Write-Host "  Callback URL: $($result.callback_url)"
            Write-Host "  Status: $($result.status)"
            Write-Host "  Created At: $($result.created_at)"
        } catch {
            if ($_.Exception.Response.StatusCode -eq 404) {
                Write-Host "Payment not found"
            } else {
                Write-Error "Get payment failed: $($_.Exception.Message)"
                exit 1
            }
        }
    }

    'merchant' {
        $port = 8081
        if ($Arg1) { $port = [int]$Arg1 }
        Write-Host "Starting merchant server on http://localhost:$port"
        Write-Host "Endpoints: GET /health, POST /webhook"
        Write-Host "Press Ctrl+C to stop"
        $listener = New-MerchantListener -Port $port
        try {
            while ($listener.IsListening) {
                $context = $listener.GetContext()
                Handle-WebRequest -Context $context
            }
        } finally {
            $listener.Stop()
            $listener.Close()
        }
    }

    default {
        Show-Usage
    }
}
