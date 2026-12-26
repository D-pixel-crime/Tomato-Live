#!/usr/bin/env python3
"""End-to-end production smoke test for Tomato Live.

Uses only the Python standard library. Reads WEBHOOK_SECRET from the process
environment or the local .env file. Does not print JWTs or secrets.

WARNING: This creates test actors, an order, a payment event, and an assignment
in the configured API's database. The application has no public cleanup API,
so these records remain until removed through a controlled database operation.
"""

from __future__ import annotations

import argparse
import hashlib
import hmac
import json
import os
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

DEFAULT_API = "https://tomato-live-xvun.onrender.com"
DEFAULT_NEAR = {"lat": 26.2183, "lng": 78.1828}


class SmokeTestError(RuntimeError):
    pass


def load_env_file(path: Path) -> dict[str, str]:
    """Read simple KEY=VALUE entries without executing shell code."""
    values: dict[str, str] = {}
    if not path.is_file():
        return values

    for raw_line in path.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("export "):
            line = line[7:].lstrip()
        if "=" not in line:
            continue
        key, value = line.split("=", 1)
        key = key.strip()
        value = value.strip()
        if not key:
            continue
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        else:
            # For unquoted values, allow a whitespace-prefixed trailing comment.
            value = value.split(" #", 1)[0].strip()
        values[key] = value
    return values


def request(
    method: str,
    base_url: str,
    path: str,
    *,
    token: str | None = None,
    body: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    timeout: float = 25,
) -> tuple[int, Any, dict[str, str]]:
    url = base_url.rstrip("/") + path
    req_headers = {"Accept": "application/json"}
    if headers:
        req_headers.update(headers)
    if token:
        req_headers["Authorization"] = f"Bearer {token}"
    data = None
    if body is not None:
        data = json.dumps(body, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
        req_headers.setdefault("Content-Type", "application/json")

    req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            raw = response.read()
            status = response.status
            response_headers = dict(response.headers.items())
    except urllib.error.HTTPError as exc:
        raw = exc.read()
        status = exc.code
        response_headers = dict(exc.headers.items()) if exc.headers else {}
    except Exception as exc:
        raise SmokeTestError(f"{method} {path}: network error: {exc}") from exc

    if not raw:
        parsed: Any = None
    else:
        text = raw.decode("utf-8", errors="replace")
        try:
            parsed = json.loads(text)
        except json.JSONDecodeError:
            parsed = text
    return status, parsed, response_headers


def require_status(actual: int, expected: int, label: str, payload: Any = None) -> None:
    if actual != expected:
        detail = ""
        if isinstance(payload, dict):
            error = payload.get("error")
            if isinstance(error, dict):
                detail = f" ({error.get('code', 'error')}: {error.get('message', '')})"
        elif isinstance(payload, str):
            detail = f" ({payload[:300]})"
        raise SmokeTestError(f"{label}: expected HTTP {expected}, received HTTP {actual}{detail}")
    print(f"[PASS] {label} — HTTP {actual}")


def parse_json_object(payload: Any, label: str) -> dict[str, Any]:
    if not isinstance(payload, dict):
        raise SmokeTestError(f"{label}: expected a JSON object")
    return payload


def read_sse_event(response: Any, timeout_label: str, max_lines: int = 80) -> tuple[str, dict[str, Any]]:
    """Read one complete SSE event (event + JSON data) from an open response."""
    event_name = "message"
    data_line = None
    for _ in range(max_lines):
        try:
            raw = response.readline()
        except Exception as exc:
            raise SmokeTestError(f"SSE {timeout_label}: failed while reading stream: {exc}") from exc
        if not raw:
            raise SmokeTestError(f"SSE {timeout_label}: stream closed before an event arrived")
        line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
        if line.startswith(":"):
            continue
        if line.startswith("event:"):
            event_name = line[6:].strip()
        elif line.startswith("data:"):
            data_line = line[5:].strip()
        elif line == "" and data_line is not None:
            try:
                data = json.loads(data_line)
            except json.JSONDecodeError as exc:
                raise SmokeTestError(f"SSE {timeout_label}: event data was not valid JSON") from exc
            if not isinstance(data, dict):
                raise SmokeTestError(f"SSE {timeout_label}: expected JSON object event data")
            return event_name, data
    raise SmokeTestError(f"SSE {timeout_label}: no complete event found")


def open_sse(base_url: str, order_id: str, token: str):
    url = base_url.rstrip("/") + f"/api/orders/{order_id}/track"
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": "text/event-stream",
            "Cache-Control": "no-cache",
        },
        method="GET",
    )
    try:
        response = urllib.request.urlopen(req, timeout=18)
    except urllib.error.HTTPError as exc:
        detail = exc.read().decode("utf-8", errors="replace")[:300]
        raise SmokeTestError(f"SSE connection: HTTP {exc.code}: {detail}") from exc
    except Exception as exc:
        raise SmokeTestError(f"SSE connection failed: {exc}") from exc
    if response.status != 200:
        response.close()
        raise SmokeTestError(f"SSE connection: expected HTTP 200, received {response.status}")
    return response


def sign_webhook(secret: str, timestamp: str, raw_body: bytes) -> str:
    message = timestamp.encode("ascii") + b"." + raw_body
    digest = hmac.new(secret.encode("utf-8"), message, hashlib.sha256).hexdigest()
    return f"t={timestamp},v1={digest}"


def main() -> int:
    parser = argparse.ArgumentParser(description="Run Tomato Live production API smoke tests.")
    parser.add_argument("--api", default=os.environ.get("TOMATO_API_URL", DEFAULT_API), help="API base URL")
    parser.add_argument("--env-file", default=".env", help="Local env file containing WEBHOOK_SECRET (default: .env)")
    parser.add_argument("--yes", action="store_true", help="Skip confirmation before creating production test records")
    args = parser.parse_args()

    base_url = args.api.rstrip("/")
    if not base_url.startswith("https://"):
        print("ERROR: Use an HTTPS API URL for this production smoke test.", file=sys.stderr)
        return 2

    env_file_values = load_env_file(Path(args.env_file))
    webhook_secret = os.environ.get("WEBHOOK_SECRET") or env_file_values.get("WEBHOOK_SECRET", "")
    if not webhook_secret:
        print(f"ERROR: WEBHOOK_SECRET was not found in the environment or {args.env_file}.", file=sys.stderr)
        return 2

    print("Tomato Live production smoke test")
    print(f"API: {base_url}")
    print("No jq or third-party Python packages are required.")
    print("\nWARNING: This test creates 1 rider, 1 restaurant, 1 customer, 1 order, a payment event, and an assignment in the API database.")
    print("The application has no public cleanup endpoint; these records will remain until removed through a controlled database operation.")
    if not args.yes:
        try:
            answer = input("Proceed with creating these production test records? [y/N]: ").strip().lower()
        except EOFError:
            answer = ""
        if answer not in ("y", "yes"):
            print("Cancelled. No requests were sent.")
            return 0

    created_ids: dict[str, str] = {}
    sse_response = None
    warnings: list[str] = []
    def mark(label: str) -> None:
        print(f"[PASS] {label}")

    try:
        # 1. Public documentation and health checks.
        status, docs_html, _ = request("GET", base_url, "/docs")
        require_status(status, 200, "API documentation page", docs_html)
        if not isinstance(docs_html, str) or "Tomato Live API Documentation" not in docs_html:
            raise SmokeTestError("/docs did not return the expected documentation HTML")
        status, spec, _ = request("GET", base_url, "/openapi.json")
        require_status(status, 200, "OpenAPI JSON", spec)
        if not isinstance(spec, dict) or spec.get("openapi") != "3.0.3":
            raise SmokeTestError("/openapi.json did not return an OpenAPI 3.0.3 document")
        required_paths = {
            "/api/eval/actors", "/api/orders", "/api/orders/{id}",
            "/api/orders/{id}/status", "/api/orders/{id}/track",
            "/api/riders/{id}/location", "/api/riders/{id}/offers",
            "/api/riders/{id}/offers/{offerId}/accept", "/api/payments/webhook",
            "/api/support/ask",
        }
        missing_paths = sorted(required_paths - set((spec.get("paths") or {}).keys()))
        if missing_paths:
            raise SmokeTestError("OpenAPI document is missing required paths: " + ", ".join(missing_paths))
        mark("OpenAPI contains all required application routes")

        status, payload, _ = request("GET", base_url, "/health")
        require_status(status, 200, "Health/readiness", payload)
        health = parse_json_object(payload, "Health response")
        if health.get("status") != "ok" or health.get("database") != "ok":
            raise SmokeTestError("Health endpoint did not report status=ok and database=ok")

        # 2. Create evaluator actors.
        status, payload, _ = request(
            "POST", base_url, "/api/eval/actors",
            body={
                "riders": 1,
                "restaurants": 1,
                "customers": 1,
                "near": DEFAULT_NEAR,
                "rider_capacity": 2,
            },
        )
        require_status(status, 201, "Create evaluator actors", payload)
        actors = parse_json_object(payload, "Actor response")
        rider = (actors.get("riders") or [None])[0]
        restaurant = (actors.get("restaurants") or [None])[0]
        customer = (actors.get("customers") or [None])[0]
        if not all(isinstance(x, dict) for x in (rider, restaurant, customer)):
            raise SmokeTestError("Actor response did not contain one rider, restaurant, and customer")
        rider_id, rider_token = rider.get("id"), rider.get("token")
        restaurant_id, restaurant_token = restaurant.get("id"), restaurant.get("token")
        customer_id, customer_token = customer.get("id"), customer.get("token")
        if not all((rider_id, rider_token, restaurant_id, restaurant_token, customer_id, customer_token)):
            raise SmokeTestError("Actor response is missing an ID or token")
        created_ids.update(rider=rider_id, restaurant=restaurant_id, customer=customer_id)
        print(f"      Rider ID: {rider_id}")
        print(f"      Restaurant ID: {restaurant_id}")
        print(f"      Customer ID: {customer_id}")
        print("      JWTs received and kept in memory (not printed or written to disk).")

        # 3. Negative auth check.
        status, payload, _ = request("GET", base_url, "/api/orders/00000000-0000-0000-0000-000000000001")
        require_status(status, 401, "Unauthenticated order access rejected", payload)

        # 4. Create an order.
        idem_key = f"prod-smoke-{int(time.time())}-{os.getpid()}"
        order_body = {
            "restaurant_id": restaurant_id,
            "total": 450,
            "delivery_location": DEFAULT_NEAR,
        }
        status, payload, _ = request(
            "POST", base_url, "/api/orders", token=customer_token,
            headers={"Idempotency-Key": idem_key}, body=order_body,
        )
        require_status(status, 201, "Create order", payload)
        order = parse_json_object(payload, "Create order response")
        order_id = order.get("id")
        if not order_id:
            raise SmokeTestError("Create order response did not contain an order ID")
        created_ids["order"] = order_id
        if order.get("status") != "PLACED" or order.get("payment_status") != "PENDING" or order.get("total") != 450:
            raise SmokeTestError("New order did not have expected PLACED/PENDING/450 fields")

        # 5. Idempotent replay.
        status, replay, _ = request(
            "POST", base_url, "/api/orders", token=customer_token,
            headers={"Idempotency-Key": idem_key}, body=order_body,
        )
        require_status(status, 200, "Idempotent replay", replay)
        if not isinstance(replay, dict) or replay.get("id") != order_id:
            raise SmokeTestError("Idempotent replay returned a different order ID")

        # 6. Same key with changed payload must conflict.
        conflict_body = dict(order_body, total=451)
        status, conflict, _ = request(
            "POST", base_url, "/api/orders", token=customer_token,
            headers={"Idempotency-Key": idem_key}, body=conflict_body,
        )
        require_status(status, 409, "Idempotency key payload conflict", conflict)

        # 7. Order lookup and payment webhook rejection.
        status, fetched, _ = request("GET", base_url, f"/api/orders/{order_id}", token=customer_token)
        require_status(status, 200, "Customer order lookup", fetched)
        if fetched.get("id") != order_id:
            raise SmokeTestError("Order lookup returned an unexpected order")

        event_id = f"evt-prod-smoke-{int(time.time())}-{os.getpid()}"
        webhook_body = {
            "id": event_id,
            "type": "payment.succeeded",
            "data": {"order_id": order_id, "amount": 450},
        }
        raw_body = json.dumps(webhook_body, separators=(",", ":")).encode("utf-8")
        timestamp = str(int(time.time()))
        bad_sig = f"t={timestamp},v1=" + ("0" * 64)
        # Send the invalid-signature request with the exact raw body.
        bad_req = urllib.request.Request(
            base_url + "/api/payments/webhook", data=raw_body,
            headers={"Content-Type": "application/json", "X-Signature": bad_sig}, method="POST",
        )
        try:
            with urllib.request.urlopen(bad_req, timeout=25) as resp:
                bad_status, bad_text = resp.status, resp.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            bad_status, bad_text = exc.code, exc.read().decode("utf-8", errors="replace")
        except Exception as exc:
            raise SmokeTestError(f"Invalid webhook signature test network error: {exc}") from exc
        if bad_status != 401:
            raise SmokeTestError(f"Invalid webhook signature should return HTTP 401, received {bad_status}: {bad_text[:200]}")
        mark("Invalid webhook signature rejected — HTTP 401")

        # 8. Valid payment webhook and replay protection.
        valid_sig = sign_webhook(webhook_secret, timestamp, raw_body)
        webhook_headers = {"X-Signature": valid_sig, "Content-Type": "application/json"}
        # Preserve the exact bytes used in the HMAC signature.
        valid_req = urllib.request.Request(
            base_url + "/api/payments/webhook", data=raw_body,
            headers=webhook_headers, method="POST",
        )
        try:
            with urllib.request.urlopen(valid_req, timeout=25) as resp:
                status, response_text = resp.status, resp.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            status, response_text = exc.code, exc.read().decode("utf-8", errors="replace")
        except Exception as exc:
            raise SmokeTestError(f"Payment webhook network error: {exc}") from exc
        try:
            payment = json.loads(response_text) if response_text else {}
        except json.JSONDecodeError:
            payment = {"raw": response_text}
        require_status(status, 200, "Valid signed payment webhook", payment)
        if payment.get("payment_status") != "SUCCEEDED":
            raise SmokeTestError("Payment webhook did not set payment_status=SUCCEEDED")

        replay_req = urllib.request.Request(
            base_url + "/api/payments/webhook", data=raw_body,
            headers=webhook_headers, method="POST",
        )
        try:
            with urllib.request.urlopen(replay_req, timeout=25) as resp:
                replay_status, replay_text = resp.status, resp.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            replay_status, replay_text = exc.code, exc.read().decode("utf-8", errors="replace")
        replay_payment = json.loads(replay_text) if replay_text else {}
        require_status(replay_status, 200, "Payment webhook replay", replay_payment)
        if replay_payment.get("already_processed") is not True:
            raise SmokeTestError("Duplicate payment event was not marked already_processed=true")

        # 9. Restaurant accepts and marks the order READY.
        for next_status in ("ACCEPTED", "READY"):
            status, updated, _ = request(
                "POST", base_url, f"/api/orders/{order_id}/status",
                token=restaurant_token, body={"status": next_status},
            )
            require_status(status, 200, f"Restaurant transition to {next_status}", updated)
            if updated.get("status") != next_status:
                raise SmokeTestError(f"Order did not transition to {next_status}")

        # 10. Rider location and async offer polling.
        status, location, _ = request(
            "POST", base_url, f"/api/riders/{rider_id}/location",
            token=rider_token, body=DEFAULT_NEAR,
        )
        require_status(status, 200, "Rider location update", location)

        offer_id = None
        deadline = time.monotonic() + 35
        while time.monotonic() < deadline:
            status, offers, _ = request(
                "GET", base_url, f"/api/riders/{rider_id}/offers", token=rider_token,
                timeout=15,
            )
            require_status(status, 200, "List rider offers", offers) if offer_id is None else None
            offers_obj = parse_json_object(offers, "Rider offers response")
            items = offers_obj.get("offers") or []
            match = next((item for item in items if item.get("order_id") == order_id), None)
            if match:
                offer_id = match.get("offer_id")
                break
            time.sleep(1)
        if not offer_id:
            raise SmokeTestError("No dispatch offer for the test order arrived within 35 seconds")
        created_ids["offer"] = offer_id
        mark("Asynchronous dispatch offer received")

        # 11. Rider accepts offer.
        status, accepted, _ = request(
            "POST", base_url, f"/api/riders/{rider_id}/offers/{offer_id}/accept",
            token=rider_token,
        )
        require_status(status, 200, "Rider accepts offer", accepted)
        if accepted.get("order_id") != order_id or accepted.get("order_status") != "READY":
            raise SmokeTestError("Offer acceptance response did not match the test order/READY state")

        # 12. SSE snapshot and live location/status events.
        sse_response = open_sse(base_url, order_id, customer_token)
        event_name, snapshot = read_sse_event(sse_response, "initial snapshot")
        if event_name != "snapshot" or snapshot.get("order_id") != order_id:
            raise SmokeTestError(f"SSE initial event was {event_name!r} or contained an unexpected order")
        mark("SSE initial database snapshot")

        # Rider location should publish location_updated to the active order stream.
        status, location, _ = request(
            "POST", base_url, f"/api/riders/{rider_id}/location",
            token=rider_token,
            body={"lat": DEFAULT_NEAR["lat"] + 0.0001, "lng": DEFAULT_NEAR["lng"] + 0.0001},
        )
        require_status(status, 200, "Second rider location update (SSE trigger)", location)
        sse_event, sse_data = read_sse_event(sse_response, "location update")
        if sse_event != "location_updated" or sse_data.get("order_id") != order_id:
            raise SmokeTestError(f"Expected location_updated SSE event, received {sse_event!r}")
        mark("SSE rider location event")

        # Rider picks up the order; status update should be broadcast.
        status, picked, _ = request(
            "POST", base_url, f"/api/orders/{order_id}/status",
            token=rider_token, body={"status": "PICKED_UP"},
        )
        require_status(status, 200, "Rider marks order PICKED_UP", picked)
        sse_event, sse_data = read_sse_event(sse_response, "status update")
        if sse_event != "status_updated" or sse_data.get("status") != "PICKED_UP":
            raise SmokeTestError(f"Expected status_updated/PICKED_UP SSE event, received {sse_event!r}")
        mark("SSE order status event")
        sse_response.close()
        sse_response = None

        # 13. Gemini grounded support while order is in progress.
        status, support, _ = request(
            "POST", base_url, "/api/support/ask", token=customer_token,
            body={
                "order_id": order_id,
                "question": "Where is my order, what is its current status, and is there any confirmed delay?",
            },
            timeout=25,
        )
        require_status(status, 200, "Grounded AI support endpoint", support)
        support_obj = parse_json_object(support, "Support response")
        mode = support_obj.get("mode")
        model = support_obj.get("model")
        tool_names = {x.get("name") for x in (support_obj.get("tool_calls") or []) if isinstance(x, dict)}
        if mode == "ai":
            if model != "gemini-3.5-flash-lite":
                warnings.append(f"AI mode used unexpected model value: {model!r}")
            if "get_order_snapshot" not in tool_names:
                raise SmokeTestError("Gemini response did not record get_order_snapshot")
            if "classify_delay_reason" not in tool_names:
                warnings.append("Gemini response did not record classify_delay_reason for this question")
            mark(f"Gemini live mode verified (model={model}, tools={', '.join(sorted(tool_names))})")
        elif mode == "fallback":
            warnings.append(f"Support endpoint fell back instead of using Gemini: {support_obj.get('fallback_reason')}")
            print(f"[WARN] Support returned deterministic fallback: {support_obj.get('fallback_reason')}")
        else:
            raise SmokeTestError(f"Support response has unexpected mode: {mode!r}")
        answer = support_obj.get("answer")
        if not isinstance(answer, str) or not answer.strip():
            raise SmokeTestError("Support response contained an empty answer")
        print(f"      Support answer preview: {answer[:220].replace(chr(10), ' ')}")

        # 14. Deliver and verify final state.
        status, delivered, _ = request(
            "POST", base_url, f"/api/orders/{order_id}/status",
            token=rider_token, body={"status": "DELIVERED"},
        )
        require_status(status, 200, "Rider marks order DELIVERED", delivered)
        if delivered.get("status") != "DELIVERED":
            raise SmokeTestError("Order did not reach DELIVERED")

        status, final_order, _ = request(
            "GET", base_url, f"/api/orders/{order_id}", token=customer_token,
        )
        require_status(status, 200, "Final order lookup", final_order)
        if final_order.get("status") != "DELIVERED" or final_order.get("payment_status") != "SUCCEEDED":
            raise SmokeTestError("Final order state/payment status did not match expected values")
        mark("Final order state DELIVERED / payment SUCCEEDED")

    except SmokeTestError as exc:
        print(f"\n[FAIL] {exc}", file=sys.stderr)
        print("\nRecords created so far (IDs only; no tokens):")
        for key, value in created_ids.items():
            print(f"  {key}: {value}")
        print("These records are in the production database and require controlled cleanup if desired.")
        return 1
    finally:
        if sse_response is not None:
            try:
                sse_response.close()
            except Exception:
                pass

    print("\nSmoke test summary")
    print(f"  Order ID: {created_ids.get('order', 'not created')}")
    print(f"  Offer ID: {created_ids.get('offer', 'not created')}")
    if warnings:
        print("  Warnings:")
        for warning in warnings:
            print(f"    - {warning}")
        print("OVERALL: API SMOKE TEST PASSED WITH WARNINGS; review Gemini warning(s) before considering AI verification complete.")
    else:
        print("OVERALL: ALL SMOKE TESTS PASSED, INCLUDING LIVE GEMINI.")
    print("\nJWTs and secrets were never printed or written to disk.")
    print("Production test actors/order/payment/assignment remain in the database; no cleanup endpoint was called.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
