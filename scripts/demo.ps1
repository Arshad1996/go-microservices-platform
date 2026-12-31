<#
.SYNOPSIS
    Runs a short end-to-end demo against a running API.

.DESCRIPTION
    Walks through the complete public flow: register a throwaway synthetic user,
    log in, read the profile, create an order (with an Idempotency-Key), replay
    the same request, fetch the order and list orders with pagination metadata.
    Requires only PowerShell (5.1 or later) and a running API.

.EXAMPLE
    ./scripts/demo.ps1
    ./scripts/demo.ps1 -BaseUrl "http://localhost:8080"
#>
[CmdletBinding()]
param(
    [string]$BaseUrl = "http://localhost:8080"
)

$ErrorActionPreference = "Stop"

function Invoke-Api {
    param(
        [string]$Method,
        [string]$Path,
        [object]$Body = $null,
        [string]$Token = "",
        [hashtable]$Headers = @{},
        [int[]]$Expect = @(200)
    )

    $requestHeaders = @{}
    if ($Token) { $requestHeaders["Authorization"] = "Bearer $Token" }
    foreach ($key in $Headers.Keys) { $requestHeaders[$key] = $Headers[$key] }

    $params = @{
        Method          = $Method
        Uri             = $BaseUrl.TrimEnd("/") + $Path
        Headers         = $requestHeaders
        UseBasicParsing = $true
        TimeoutSec      = 15
    }
    if ($null -ne $Body) {
        $params["ContentType"] = "application/json"
        $params["Body"] = ($Body | ConvertTo-Json -Depth 8 -Compress)
    }

    try {
        $response = Invoke-WebRequest @params
        $status = [int]$response.StatusCode
        $json = $null
        if ($response.Content) { $json = $response.Content | ConvertFrom-Json }
        if ($Expect -notcontains $status) {
            throw "Expected HTTP $($Expect -join '/') but got $status for $Method $Path"
        }
        return [pscustomobject]@{
            Status   = $status
            Json     = $json
            Replayed = [bool]($response.Headers["Idempotent-Replayed"] -eq "true")
            RequestID = [string]$response.Headers["X-Request-ID"]
        }
    }
    catch {
        # Re-throw our own expectation failures unchanged.
        if ($_.Exception.Message -like "Expected HTTP*") { throw }
        $status = 0
        if ($_.Exception.Response) { $status = [int]$_.Exception.Response.StatusCode }
        if ($status -ne 0 -and ($Expect -notcontains $status)) {
            $detail = ""
            if ($_.ErrorDetails -and $_.ErrorDetails.Message) { $detail = $_.ErrorDetails.Message }
            throw "Expected HTTP $($Expect -join '/') but got $status for $Method $Path $detail"
        }
        if ($status -eq 0) {
            throw "Request to $BaseUrl failed. Is the API running? ($($_.Exception.Message))"
        }
        $json = $null
        if ($_.ErrorDetails -and $_.ErrorDetails.Message) { $json = $_.ErrorDetails.Message | ConvertFrom-Json }
        return [pscustomobject]@{ Status = $status; Json = $json; Replayed = $false; RequestID = "" }
    }
}

Write-Host "API base URL: $BaseUrl"

$health = Invoke-Api -Method "GET" -Path "/healthz" -Expect @(200)
Write-Host "1. GET /healthz -> $($health.Status) $($health.Json.status)"

$suffix = [guid]::NewGuid().ToString("N").Substring(0, 10)
$email = "demo-$suffix@example.com"
$password = "DemoPassw0rd!"
$register = Invoke-Api -Method "POST" -Path "/api/v1/auth/register" -Expect @(201) -Body @{
    email        = $email
    password     = $password
    display_name = "Demo $suffix"
}
Write-Host "2. POST /api/v1/auth/register -> $($register.Status) user=$($register.Json.user.id)"

$login = Invoke-Api -Method "POST" -Path "/api/v1/auth/login" -Expect @(200) -Body @{ email = $email; password = $password }
$token = $login.Json.tokens.access_token
Write-Host "3. POST /api/v1/auth/login -> $($login.Status) access token expires in $($login.Json.tokens.expires_in)s"

$me = Invoke-Api -Method "GET" -Path "/api/v1/users/me" -Token $token -Expect @(200)
Write-Host "4. GET /api/v1/users/me -> $($me.Status) $($me.Json.user.email) roles=$($me.Json.user.roles -join ',')"

$orderBody = @{
    currency = "USD"
    items    = @(
        @{ sku = "sku-keyboard-01"; name = "Mechanical Keyboard"; quantity = 1; unit_price_minor = 7999 },
        @{ sku = "sku-cable-01"; name = "USB-C Cable 2m"; quantity = 2; unit_price_minor = 1299 }
    )
}
$idemKey = "demo-$suffix-order-1"
$created = Invoke-Api -Method "POST" -Path "/api/v1/orders" -Token $token -Headers @{ "Idempotency-Key" = $idemKey } -Body $orderBody -Expect @(201)
$order = $created.Json.order
Write-Host "5. POST /api/v1/orders -> $($created.Status) id=$($order.id) total_minor=$($order.total_minor) items=$($order.items.Count)"

$replay = Invoke-Api -Method "POST" -Path "/api/v1/orders" -Token $token -Headers @{ "Idempotency-Key" = $idemKey } -Body $orderBody -Expect @(201)
if (-not $replay.Replayed -or $replay.Json.order.id -ne $order.id) {
    throw "Idempotent replay did not return the original order."
}
Write-Host "6. POST /api/v1/orders (same Idempotency-Key) -> $($replay.Status) replayed=$($replay.Replayed) same order id"

$fetched = Invoke-Api -Method "GET" -Path "/api/v1/orders/$($order.id)" -Token $token -Expect @(200)
Write-Host "7. GET /api/v1/orders/{id} -> $($fetched.Status) status=$($fetched.Json.order.status) total_minor=$($fetched.Json.order.total_minor)"

$list = Invoke-Api -Method "GET" -Path "/api/v1/orders?limit=10" -Token $token -Expect @(200)
Write-Host "8. GET /api/v1/orders?limit=10 -> $($list.Status) count=$($list.Json.orders.Count) has_more=$($list.Json.page.has_more)"

$unauth = Invoke-Api -Method "GET" -Path "/api/v1/users/me" -Expect @(401)
Write-Host "9. GET /api/v1/users/me without a token -> $($unauth.Status) code=$($unauth.Json.error.code)"

Write-Host ""
Write-Host "Demo complete. Order event 'order.created' was written to the outbox in the same transaction;"
Write-Host "the relay publishes it to RabbitMQ when the relay process is running (docker compose up)."
