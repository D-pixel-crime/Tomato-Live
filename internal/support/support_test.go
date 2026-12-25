package support

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/google/uuid"
)

type fakeDataSource struct {
	rec   repository.TrackingRecord
	facts repository.DelayFacts
	err   error
}

func (f fakeDataSource) GetTrackingOrder(context.Context, uuid.UUID) (repository.TrackingRecord, error) {
	if f.err != nil {
		return repository.TrackingRecord{}, f.err
	}
	return f.rec, nil
}

func (f fakeDataSource) GetDelayFacts(context.Context, uuid.UUID) (repository.DelayFacts, error) {
	if f.err != nil {
		return repository.DelayFacts{}, f.err
	}
	return f.facts, nil
}

func TestClassifyDelayRules(t *testing.T) {
	if RiderStaleLocationThreshold != dispatch.DefaultRiderStaleAfter {
		t.Fatalf("expected RiderStaleLocationThreshold (%s) to match dispatch.DefaultRiderStaleAfter (%s)", RiderStaleLocationThreshold, dispatch.DefaultRiderStaleAfter)
	}

	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	oid := uuid.New()
	riderID := uuid.New()
	lat, lng := 26.21, 78.18
	freshSeen := now.Add(-59 * time.Second)
	staleAtThreshold := now.Add(-60 * time.Second)
	staleSeen := now.Add(-5 * time.Minute)
	noRiderErr := "no_eligible_rider"

	tests := []struct {
		name      string
		facts     repository.DelayFacts
		wantCode  string
		wantConf  bool
		wantEvSub string
	}{
		{
			name: "payment pending",
			facts: repository.DelayFacts{
				OrderID:       oid,
				Status:        orders.StatusPlaced,
				PaymentStatus: orders.PaymentPending,
				ObservedAt:    now,
				UpdatedAt:     now.Add(-2 * time.Minute),
			},
			wantCode:  "payment_pending",
			wantConf:  true,
			wantEvSub: "PENDING",
		},
		{
			name: "restaurant preparation delayed",
			facts: repository.DelayFacts{
				OrderID:       oid,
				Status:        orders.StatusAccepted,
				PaymentStatus: orders.PaymentSucceeded,
				ObservedAt:    now,
				UpdatedAt:     now.Add(-25 * time.Minute),
			},
			wantCode:  "restaurant_preparation_delayed",
			wantConf:  true,
			wantEvSub: "25 minutes",
		},
		{
			name: "no rider available after expired offers",
			facts: repository.DelayFacts{
				OrderID:            oid,
				Status:             orders.StatusReady,
				PaymentStatus:      orders.PaymentSucceeded,
				ExpiredOfferCount:  2,
				PendingJobAttempts: 3,
				LastDispatchError:  &noRiderErr,
				ObservedAt:         now,
				UpdatedAt:          now.Add(-4 * time.Minute),
			},
			wantCode:  "no_rider_available_after_expired_offers",
			wantConf:  true,
			wantEvSub: "expired_offer_count is 2",
		},
		{
			name: "rider location missing is unconfirmed",
			facts: repository.DelayFacts{
				OrderID:         oid,
				Status:          orders.StatusPickedUp,
				PaymentStatus:   orders.PaymentSucceeded,
				AssignedRiderID: &riderID,
				ObservedAt:      now,
				UpdatedAt:       now.Add(-3 * time.Minute),
			},
			wantCode:  "rider_location_missing",
			wantConf:  false,
			wantEvSub: "missing",
		},
		{
			name: "rider location stale is confirmed",
			facts: repository.DelayFacts{
				OrderID:         oid,
				Status:          orders.StatusPickedUp,
				PaymentStatus:   orders.PaymentSucceeded,
				AssignedRiderID: &riderID,
				RiderLat:        &lat,
				RiderLng:        &lng,
				RiderLastSeenAt: &staleSeen,
				ObservedAt:      now,
				UpdatedAt:       now.Add(-6 * time.Minute),
			},
			wantCode:  "rider_location_stale",
			wantConf:  true,
			wantEvSub: "300 seconds ago",
		},
		{
			name: "rider location stale at 60s threshold",
			facts: repository.DelayFacts{
				OrderID:         oid,
				Status:          orders.StatusPickedUp,
				PaymentStatus:   orders.PaymentSucceeded,
				AssignedRiderID: &riderID,
				RiderLat:        &lat,
				RiderLng:        &lng,
				RiderLastSeenAt: &staleAtThreshold,
				ObservedAt:      now,
				UpdatedAt:       now.Add(-2 * time.Minute),
			},
			wantCode:  "rider_location_stale",
			wantConf:  true,
			wantEvSub: "60 seconds ago",
		},
		{
			name: "rider on track with fresh location",
			facts: repository.DelayFacts{
				OrderID:         oid,
				Status:          orders.StatusPickedUp,
				PaymentStatus:   orders.PaymentSucceeded,
				AssignedRiderID: &riderID,
				RiderLat:        &lat,
				RiderLng:        &lng,
				RiderLastSeenAt: &freshSeen,
				ObservedAt:      now,
				UpdatedAt:       now.Add(-2 * time.Minute),
			},
			wantCode:  "on_track",
			wantConf:  true,
			wantEvSub: "59 seconds ago",
		},
		{
			name: "delivered order",
			facts: repository.DelayFacts{
				OrderID:       oid,
				Status:        orders.StatusDelivered,
				PaymentStatus: orders.PaymentSucceeded,
				ObservedAt:    now,
				UpdatedAt:     now.Add(-1 * time.Minute),
			},
			wantCode:  "order_delivered",
			wantConf:  true,
			wantEvSub: "DELIVERED",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyDelay(tc.facts)
			if got.Reason != tc.wantCode {
				t.Fatalf("expected reason %q, got %q", tc.wantCode, got.Reason)
			}
			if got.Confirmed != tc.wantConf {
				t.Fatalf("expected confirmed=%t, got %t", tc.wantConf, got.Confirmed)
			}
			if !strings.Contains(strings.Join(got.Evidence, " | "), tc.wantEvSub) {
				t.Fatalf("expected evidence containing %q, got %v", tc.wantEvSub, got.Evidence)
			}
		})
	}
}

func TestSupportToolsAndFallbackWithoutAPIKey(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	orderID := uuid.New()
	customerID := uuid.New()
	otherCustomerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()

	ds := fakeDataSource{
		rec: repository.TrackingRecord{
			OrderID:         orderID,
			CustomerID:      customerID,
			RestaurantID:    restaurantID,
			AssignedRiderID: &riderID,
			Status:          orders.StatusReady,
			PaymentStatus:   orders.PaymentSucceeded,
			DeliveryLat:     26.25,
			DeliveryLng:     78.18,
			// No rider location recorded -> ETA must be null.
			CreatedAt: now.Add(-10 * time.Minute),
			UpdatedAt: now.Add(-2 * time.Minute),
		},
		facts: repository.DelayFacts{
			OrderID:         orderID,
			CustomerID:      customerID,
			RestaurantID:    restaurantID,
			AssignedRiderID: &riderID,
			Status:          orders.StatusReady,
			PaymentStatus:   orders.PaymentSucceeded,
			ObservedAt:      now,
			UpdatedAt:       now.Add(-2 * time.Minute),
		},
	}

	svc := NewService(ds, Config{APIKey: ""})

	// Unauthorized caller cannot run either tool.
	if _, err := svc.GetOrderSnapshot(context.Background(), otherCustomerID, auth.RoleCustomer, orderID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden from GetOrderSnapshot, got %v", err)
	}
	if _, err := svc.ClassifyDelayReason(context.Background(), otherCustomerID, auth.RoleCustomer, orderID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden from ClassifyDelayReason, got %v", err)
	}

	// Authorized fallback response without API key.
	resp, err := svc.Ask(context.Background(), customerID, auth.RoleCustomer, orderID, "Where is my order?")
	if err != nil {
		t.Fatalf("Ask failed: %v", err)
	}
	if resp.Mode != "fallback" {
		t.Fatalf("expected fallback mode, got %q", resp.Mode)
	}
	if resp.FallbackReason == nil || *resp.FallbackReason != "ai_not_configured" {
		t.Fatalf("expected ai_not_configured fallback reason, got %v", resp.FallbackReason)
	}
	if resp.Model != nil {
		t.Fatalf("expected nil model in fallback mode, got %v", resp.Model)
	}
	if resp.Snapshot == nil || resp.Snapshot.ETA != nil || resp.Snapshot.RiderLocation != nil {
		t.Fatalf("expected snapshot with null rider_location and null eta, got %+v", resp.Snapshot)
	}
	if resp.Delay == nil || resp.Delay.Reason != "rider_location_missing" || resp.Delay.Confirmed {
		t.Fatalf("expected unconfirmed rider_location_missing delay, got %+v", resp.Delay)
	}
	if !strings.Contains(strings.ToLower(resp.Answer), "unavailable") {
		t.Fatalf("fallback answer must state unavailable data, got %q", resp.Answer)
	}
	if strings.Contains(strings.ToLower(resp.Answer), "moving") {
		t.Fatalf("fallback answer must not claim rider is moving when location is missing, got %q", resp.Answer)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].Name != ToolGetOrderSnapshot || resp.ToolCalls[1].Name != ToolClassifyDelay {
		t.Fatalf("unexpected tool calls recorded: %+v", resp.ToolCalls)
	}
}

func TestSupportAskWithMockGeminiFunctionCallingAndThoughtSignature(t *testing.T) {
	const testKey = "test-gemini-key-do-not-leak"
	const testModel = "gemini-3.5-flash-lite"
	const testSig = "sig_abc123_preserve_me"

	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	orderID := uuid.New()
	otherOrderID := uuid.New()
	customerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()
	lat, lng := 26.20, 78.18
	seen := now.Add(-10 * time.Second)

	ds := fakeDataSource{
		rec: repository.TrackingRecord{
			OrderID:         orderID,
			CustomerID:      customerID,
			RestaurantID:    restaurantID,
			AssignedRiderID: &riderID,
			Status:          orders.StatusPickedUp,
			PaymentStatus:   orders.PaymentSucceeded,
			DeliveryLat:     26.245,
			DeliveryLng:     78.18,
			RiderLat:        &lat,
			RiderLng:        &lng,
			RiderLastSeenAt: &seen,
			CreatedAt:       now.Add(-15 * time.Minute),
			UpdatedAt:       now.Add(-2 * time.Minute),
		},
		facts: repository.DelayFacts{
			OrderID:         orderID,
			CustomerID:      customerID,
			RestaurantID:    restaurantID,
			AssignedRiderID: &riderID,
			Status:          orders.StatusPickedUp,
			PaymentStatus:   orders.PaymentSucceeded,
			RiderLat:        &lat,
			RiderLng:        &lng,
			RiderLastSeenAt: &seen,
			ObservedAt:      now,
			UpdatedAt:       now.Add(-2 * time.Minute),
		},
	}

	var calls atomic.Int32
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/"+testModel+":generateContent" {
			t.Errorf("unexpected endpoint path: %q", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != testKey {
			t.Errorf("missing expected x-goog-api-key header")
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header on Gemini request")
		}

		var req geminiRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode Gemini request: %v", err)
		}
		if req.SystemInstruction == nil || len(req.SystemInstruction.Parts) == 0 {
			t.Errorf("expected systemInstruction")
		}
		// Verify exact 2 tool declarations exposed.
		if len(req.Tools) != 1 || len(req.Tools[0].FunctionDeclarations) != 2 {
			t.Errorf("unexpected tool declarations: %+v", req.Tools)
		} else {
			decls := req.Tools[0].FunctionDeclarations
			if decls[0].Name != "get_order_snapshot" || decls[1].Name != "classify_delay_reason" {
				t.Errorf("unexpected tool names: %q, %q", decls[0].Name, decls[1].Name)
			}
		}

		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{
					{
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{
									"text":             "Checking order details...",
									"thought":          true,
									"thoughtSignature": "sig_thought_part",
								},
								{
									"thoughtSignature": testSig,
									"functionCall": map[string]any{
										"id":   "fc_1",
										"name": "get_order_snapshot",
										"args": map[string]any{"order_id": orderID.String()},
									},
								},
								{
									"functionCall": map[string]any{
										"id":   "fc_2",
										"name": "classify_delay_reason",
										"args": map[string]any{"order_id": orderID.String()},
									},
								},
								{
									"functionCall": map[string]any{
										"id":   "fc_3",
										"name": "get_order_snapshot",
										"args": map[string]any{"order_id": otherOrderID.String()},
									},
								},
							},
						},
					},
				},
			})
			return
		}

		// Verify thoughtSignature was replayed on the model turn.
		sawSig := false
		sawCrossOrderForbidden := false
		sawSnapshotResult := false
		for _, c := range req.Contents {
			if c.Role == "model" {
				for _, p := range c.Parts {
					if p.ThoughtSignature == testSig && p.FunctionCall != nil && p.FunctionCall.Name == "get_order_snapshot" {
						sawSig = true
					}
				}
			}
			if c.Role == "user" {
				for _, p := range c.Parts {
					if p.FunctionResponse == nil {
						continue
					}
					if p.FunctionResponse.ID == "fc_1" && p.FunctionResponse.Name == "get_order_snapshot" {
						if p.FunctionResponse.Response["status"] == "PICKED_UP" {
							sawSnapshotResult = true
						}
					}
					if p.FunctionResponse.ID == "fc_3" {
						if raw, err := json.Marshal(p.FunctionResponse.Response); err == nil && strings.Contains(string(raw), "forbidden") {
							sawCrossOrderForbidden = true
						}
					}
				}
			}
		}
		if !sawSig {
			t.Errorf("thoughtSignature was not preserved when replaying model functionCall turn")
		}
		if !sawSnapshotResult {
			t.Errorf("expected real snapshot status in fc_1 functionResponse")
		}
		if !sawCrossOrderForbidden {
			t.Errorf("expected cross-order tool call to be rejected with forbidden")
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{
							{"text": "Internal reasoning hidden", "thought": true},
							{"text": "Your order is PICKED_UP and payment SUCCEEDED. Reason: on_track."},
						},
					},
				},
			},
		})
	}))
	defer mockServer.Close()

	svc := NewService(ds, Config{
		APIKey:    testKey,
		BaseURL:   mockServer.URL,
		Model:     testModel,
		ETAConfig: tracking.ETAConfig{AvgSpeedKMH: 30, BufferMinutes: 3},
	})

	resp, err := svc.Ask(context.Background(), customerID, auth.RoleCustomer, orderID, "Is my order delayed?")
	if err != nil {
		t.Fatalf("Ask failed: %v", err)
	}
	if resp.Mode != "ai" || resp.FallbackReason != nil {
		t.Fatalf("expected ai mode with nil fallback_reason, got mode=%q reason=%v", resp.Mode, resp.FallbackReason)
	}
	if resp.Model == nil || *resp.Model != testModel {
		t.Fatalf("expected model %s, got %v", testModel, resp.Model)
	}
	if resp.Snapshot == nil || resp.Snapshot.ETA == nil {
		t.Fatalf("expected grounded snapshot with ETA, got %+v", resp.Snapshot)
	}
	if resp.Delay == nil || resp.Delay.Reason != "on_track" {
		t.Fatalf("expected on_track delay classification, got %+v", resp.Delay)
	}
	if strings.Contains(resp.Answer, "Internal reasoning hidden") {
		t.Fatalf("thought part leaked into final answer: %q", resp.Answer)
	}
	if strings.Contains(resp.Answer, testKey) {
		t.Fatalf("response leaked API key")
	}
}

func TestSupportAskFallsBackOnProviderErrorMissingAndInvalidToolCalls(t *testing.T) {
	const testKey = "test-gemini-error-secret"
	now := time.Now().UTC()
	orderID := uuid.New()
	customerID := uuid.New()
	restaurantID := uuid.New()

	ds := fakeDataSource{
		rec: repository.TrackingRecord{
			OrderID:       orderID,
			CustomerID:    customerID,
			RestaurantID:  restaurantID,
			Status:        orders.StatusPlaced,
			PaymentStatus: orders.PaymentPending,
			DeliveryLat:   26.2,
			DeliveryLng:   78.18,
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		facts: repository.DelayFacts{
			OrderID:       orderID,
			CustomerID:    customerID,
			RestaurantID:  restaurantID,
			Status:        orders.StatusPlaced,
			PaymentStatus: orders.PaymentPending,
			ObservedAt:    now,
			UpdatedAt:     now,
		},
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream exploded "+testKey, http.StatusInternalServerError)
	}))
	defer errServer.Close()

	svcErr := NewService(ds, Config{APIKey: testKey, BaseURL: errServer.URL, Model: "gemini-3.5-flash-lite"})
	respErr, err := svcErr.Ask(context.Background(), customerID, auth.RoleCustomer, orderID, "Where is my order?")
	if err != nil {
		t.Fatalf("Ask should fall back on provider error, got err: %v", err)
	}
	if respErr.Mode != "fallback" || respErr.FallbackReason == nil || *respErr.FallbackReason != "ai_provider_unavailable" {
		t.Fatalf("unexpected fallback on provider error: %+v", respErr)
	}
	if strings.Contains(respErr.Answer, testKey) {
		t.Fatalf("fallback answer leaked API key")
	}

	noToolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"text": "Your rider is 2 minutes away!"}},
					},
				},
			},
		})
	}))
	defer noToolServer.Close()

	svcNoTool := NewService(ds, Config{APIKey: testKey, BaseURL: noToolServer.URL, Model: "gemini-3.5-flash-lite"})
	respNoTool, err := svcNoTool.Ask(context.Background(), customerID, auth.RoleCustomer, orderID, "Where is my order?")
	if err != nil {
		t.Fatalf("Ask should fall back when model skips tool calls, got err: %v", err)
	}
	if respNoTool.Mode != "fallback" || respNoTool.FallbackReason == nil || *respNoTool.FallbackReason != "ai_missing_tool_calls" {
		t.Fatalf("unexpected fallback on missing tool calls: %+v", respNoTool)
	}
	if strings.Contains(respNoTool.Answer, "2 minutes away") {
		t.Fatalf("ungrounded AI hallucination must not be returned")
	}

	invalidToolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{
							{"functionCall": map[string]any{"name": "", "args": map[string]any{}}},
						},
					},
				},
			},
		})
	}))
	defer invalidToolServer.Close()

	svcInvalid := NewService(ds, Config{APIKey: testKey, BaseURL: invalidToolServer.URL, Model: "gemini-3.5-flash-lite"})
	respInvalid, err := svcInvalid.Ask(context.Background(), customerID, auth.RoleCustomer, orderID, "Where is my order?")
	if err != nil {
		t.Fatalf("Ask should fall back on invalid tool call, got err: %v", err)
	}
	if respInvalid.Mode != "fallback" || respInvalid.FallbackReason == nil || *respInvalid.FallbackReason != "ai_provider_unavailable" {
		t.Fatalf("unexpected fallback on invalid tool call: %+v", respInvalid)
	}
}
