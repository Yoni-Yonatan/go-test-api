<#
.SYNOPSIS
Payment API Client - PowerShell version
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
    Write-Host "  .\client.ps1 health                                    - Check server health"
    Write-Host "  .\client.ps1 create <amount> <currency> <ref> <callback_url>  - Create payment"
    Write-Host "  .\client.ps1 create-with-merchant <amount> <currency> <ref> <callback_url>  - Start merchant + create payment"
    Write-Host "  .\client.ps1 get <payment_id>                        - Get payment status"
    Write-Host "  .\client.ps1 merchant                                - Start merchant server on port 8081"
    exit 1
}

function Start-MerchantBackground {
    param([int]$Port = 8081)
    
    # Start a simple HTTP listener in background for webhooks
    $listener = New-Object System.Net.HttpListener
    $listener.Prefixes.Add("http://localhost:$Port/")
    $listener.Start()
    Write-Host "Merchant server started on http://localhost:$Port"
    
    # Register cleanup
    $global:merchantListener = $listener
    
    # Start background job to handle requests
    $job = Start-Job -ScriptBlock {
        param($listener)
        while ($listener.IsListening) {
            try {
                $context = $listener.GetContext()
                $request = $context.Request
                $response = $context.Response
                
                if ($request.HttpMethod -eq "POST" -and $request.Url.AbsolutePath -eq "/webhook") {
                    $body = [System.Text.Encoding]::UTF8.GetString((New-Object System.IO.StreamReader($request.InputStream)).ReadToEnd())
                    
                    $eventId = $request.Headers["X-Chapa-Event-ID"]
                    $timestamp = $request.Headers["X-Chapa-Timestamp"]
                    $signature = $request.Headers["X-Chapa-Signature"]
                    
                    $secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
                    $signedValue = $timestamp + "." + $body
                    $mac = [System.Security.Cryptography.HMACSHA256]::new([System.Text.Encoding]::UTF8.GetBytes($secret))
                    $hash = $mac.ComputeHash([System.Text.Encoding]::UTF8.GetBytes($signedValue))
                    $expectedSig = "v1=" + [System.BitConverter]::ToString($hash).Replace("-", "").ToLower()
                    
                    $valid = [System.Security.Cryptography.CryptographicOperations]::FixedTimeEquals([System.Text.Encoding]::UTF8.GetBytes($signature), [System.Text.Encoding]::UTF8.GetBytes($expectedSig))
                    
                    Write-Host "`n=== WEBHOOK RECEIVED ==="
                    Write-Host "Event ID: $eventId"
                    Write-Host "Timestamp: $timestamp"
                    Write-Host "Valid: $valid"
                    Write-Host "Payload: $body"
                    
                    if ($valid) {
                        $response.StatusCode = 200
                        $response.ContentType = "application/json"
                        $buffer = [System.Text.Encoding]::UTF8.GetBytes('{"received":true}')
                    } else {
                        $response.StatusCode = 401
                        $response.ContentType = "application/json"
                        $buffer = [System.Text.Encoding]::UTF8.GetBytes('{"received":false}')
                    }
                    $response.ContentLength64 = $buffer.Length
                    $response.OutputStream.Write($buffer, 0, $buffer.Length)
                    $response.OutputStream.Close()
                } elseif ($request.HttpMethod -eq "GET" -and $request.Url.AbsolutePath -eq "/health") {
                    $response.StatusCode = 200
                    $response.ContentType = "application/json"
                    $buffer = [System.Text.Encoding]::UTF8.GetBytes('{"status":"ok","service":"merchant"}')
                    $response.ContentLength64 = $buffer.Length
                    $response.OutputStream.Write($buffer, 0, $buffer.Length)
                    $response.OutputStream.Close()
                } else {
                    $response.StatusCode = 404
                    $response.Close()
                }
            } catch {
                Write-Host "Error: $($_.Exception.Message)"
            }
        }
    } -ArgumentList $listener
    
    $global:merchantJob = $job
    Start-Sleep -Milliseconds 500
    Write-Host "Merchant server ready on http://localhost:$Port"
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

        $body = @{
            amount = [int64]$Arg1
            currency = $Arg2
            client_reference = $Arg3
            callback_url = $Arg4
        } | ConvertTo-Json -Compress

        try {
            $result = Invoke-RestMethod -Uri "$ServerUrl/api/v1/payments" -Method Post -ContentType "application/json" -Body $body -Headers @{Authorization = "Bearer $ApiToken"}
            Write-Host "Payment created:"
            Write-Host "  Payment ID: $($result.payment_id)"
            Write-Host "  Request ID: $($result.request_id)"
            Write-Host "  Status: $($result.status)"
            Write-Host "  Message: $($result.message)"
        } catch {
            Write-Error "Create payment failed: $($_.Exception.Message)"
            exit 1
        }
    }

    'create-with-merchant' {
        if (-not $Arg1 -or -not $Arg2 -or -not $Arg3 -or -not $Arg4) {
            Show-Usage
        }
        
        # Extract port from callback URL
        $callbackUrl = $Arg4
        $uri = [System.Uri]$callbackUrl
        $merchantPort = $uri.Port
        
        # Start Go merchant server in background using go run
        Write-Host "Starting Go merchant server on port $merchantPort..."
        $clientDir = "C:\Users\yoniy\Desktop\go simple webhook\client"
        $merchantProcess = Start-Process -FilePath "go" -ArgumentList "run", ".", "merchant", "--port", $merchantPort.ToString() -WorkingDirectory $clientDir -WindowStyle Hidden -PassThru
        $global:merchantProcess = $merchantProcess
        Write-Host "Go merchant server started on port $merchantPort (PID: $($merchantProcess.Id))"
        Start-Sleep -Seconds 3
        
        # Create payment
        $body = @{
            amount = [int64]$Arg1
            currency = $Arg2
            client_reference = $Arg3
            callback_url = $Arg4
        } | ConvertTo-Json -Compress

        try {
            $result = Invoke-RestMethod -Uri "$ServerUrl/api/v1/payments" -Method Post -ContentType "application/json" -Body $body -Headers @{Authorization = "Bearer $ApiToken"}
            Write-Host "Payment created:"
            Write-Host "  Payment ID: $($result.payment_id)"
            Write-Host "  Request ID: $($result.request_id)"
            Write-Host "  Status: $($result.status)"
            Write-Host "  Message: $($result.message)"
        } catch {
            Write-Error "Create payment failed: $($_.Exception.Message)"
            exit 1
        }
    }

    'get' {
        if (-not $Arg1) {
            Show-Usage
        }

        try {
            $result = Invoke-RestMethod -Uri "$ServerUrl/api/v1/payments/$Arg1" -Method Get -Headers @{Authorization = "Bearer $ApiToken"}
            Write-Host "Payment:"
            Write-Host "  ID: $($result.ID)"
            Write-Host "  Request ID: $($result.RequestID)"
            Write-Host "  Client Reference: $($result.ClientReference)"
            Write-Host "  Amount: $($result.Amount)"
            Write-Host "  Currency: $($result.Currency)"
            Write-Host "  Callback URL: $($result.CallbackURL)"
            Write-Host "  Status: $($result.Status)"
            Write-Host "  Created At: $($result.CreatedAt)"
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
        Write-Host "Starting merchant server on port 8081..."
        Write-Host "This will listen for webhooks at http://localhost:8081/webhook"
        Write-Host "Press Ctrl+C to stop"
        # Note: PowerShell can't easily run a persistent HTTP server
        Write-Host "Use 'go run . merchant' from the client folder instead"
    }

    default {
        Show-Usage
    }
}