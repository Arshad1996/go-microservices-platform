<#
.SYNOPSIS
    Seeds synthetic demo data through the public HTTP API.

.DESCRIPTION
    Registers two demo accounts (or reuses them when they already exist), logs in
    and creates a few small orders with idempotency keys. Safe to run repeatedly:
    idempotent replays return the original order instead of creating duplicates.

    The credentials below are synthetic demo values for a local stack only.

.EXAMPLE
    ./scripts/seed.ps1
    ./scripts/seed.ps1 -BaseUrl "http://localhost:8080"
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
        [hashtable]$Headers = @{}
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
        $json = $null
        if ($response.Content) { $json = $response.Content | ConvertFrom-Json }
        return [pscustomobject]@{ Status = [int]$response.StatusCode; Json = $json; Replayed = [bool]($response.Headers["Idempotent-Replayed"] -eq "true") }
    }
    catch {
        # Re-throw our own expectation failures unchanged.
        if ($_.Exception.Message -like "Expected HTTP*") { throw }
        $status = 0
        if ($_.Exception.Response) { $status = [int]$_.Exception.Response.StatusCode }
        $json = $null
        if ($_.ErrorDetails -and $_.ErrorDetails.Message) {
            try { $json = $_.ErrorDetails.Message | ConvertFrom-Json } catch { $json = $null }
        }
        return [pscustomobject]@{ Status = $status; Json = $json; Replayed = $false }
    }
}

$demoPassword = "DemoPassw0rd!"
$users = @(
    @{ Email = "demo1@example.com"; DisplayName = "Demo User One" },
    @{ Email = "demo2@example.com"; DisplayName = "Demo User Two" }
)

foreach ($user in $users) {
    $register = Invoke-Api -Method "POST" -Path "/api/v1/auth/register" -Body @{
        email        = $user.Email
        password     = $demoPassword
        display_name = $user.DisplayName
    }
    if ($register.Status -eq 201) {
        Write-Host "Registered $($user.Email)"
    }
    elseif ($register.Status -eq 409) {
        Write-Host "Already registered: $($user.Email)"
    }
    else {
        throw "Register failed for $($user.Email): HTTP $($register.Status) $($register.Json | ConvertTo-Json -Compress)"
    }

    $login = Invoke-Api -Method "POST" -Path "/api/v1/auth/login" -Body @{
        email    = $user.Email
        password = $demoPassword
    }
    if ($login.Status -ne 200) {
        throw "Login failed for $($user.Email): HTTP $($login.Status)"
    }
    $token = $login.Json.tokens.access_token

    $slug = $user.Email.Split("@")[0]
    $orders = @(
        @{
            key    = "seed-$slug-1"
            body   = @{ currency = "USD"; items = @(
                    @{ sku = "sku-keyboard-01"; name = "Mechanical Keyboard"; quantity = 1; unit_price_minor = 7999 },
                    @{ sku = "sku-cable-01"; name = "USB-C Cable 2m"; quantity = 2; unit_price_minor = 1299 }
                ) }
        },
        @{
            key    = "seed-$slug-2"
            body   = @{ currency = "EUR"; items = @(
                    @{ sku = "sku-mouse-01"; name = "Wireless Mouse"; quantity = 1; unit_price_minor = 3499 }
                ) }
        }
    )

    foreach ($order in $orders) {
        $result = Invoke-Api -Method "POST" -Path "/api/v1/orders" -Token $token -Headers @{ "Idempotency-Key" = $order.key } -Body $order.body
        if ($result.Status -ne 201) {
            throw "Order $($order.key) failed: HTTP $($result.Status) $($result.Json | ConvertTo-Json -Compress -Depth 8)"
        }
        $verb = "created"
        if ($result.Replayed) { $verb = "replayed (already existed)" }
        Write-Host ("Order {0} {1}: id={2} total_minor={3} {4}" -f $order.key, $verb, $result.Json.order.id, $result.Json.order.total_minor, $result.Json.order.currency)
    }
}

Write-Host ""
Write-Host "Seed complete. Demo login: demo1@example.com / $demoPassword (synthetic demo account)."
Write-Host "Try: Invoke-RestMethod '$BaseUrl/healthz'"
