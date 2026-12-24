package support

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/orders"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/google/uuid"
)

const (
	ToolGetOrderSnapshot    = "get_order_snapshot"
	ToolClassifyDelay       = "classify_delay_reason"
	DefaultAIBaseURL        = "https://api.openai.com/v1"
	DefaultAIModel          = "gpt-4o-mini"
	DefaultAITimeout        = 15 * time.Second
	maxToolCallRounds       = 4
	maxProviderBodyBytes    = 1 << 20
	maxQuestionChars        = 500
	modeAI                  = "ai"
	modeFallback            = "fallback"
	fallbackNotConfigured   = "ai_not_configured"
	fallbackProviderError   = "ai_provider_unavailable"
	fallbackNoToolGrounding = "ai_missing_tool_calls"
)

const systemPrompt = `You are the Tomato Live order support assistant.
Answer the user's question ONLY using facts returned by the provided tools: get_order_snapshot and classify_delay_reason.
Rules:
1. Always call get_order_snapshot first for the order_id in the user request. Call classify_delay_reason when the question asks about delays, waiting, ETA, or why the order has not arrived or moved.
2. Never invent, estimate, or guess order status, payment status, rider assignment, rider location, ETA, or delay reasons.
3. If data is null or missing (for example, no assigned rider, no rider location, or ETA is null), explicitly say that the data is unavailable.
4. Do not claim a rider is moving or that an ETA exists unless the tool result explicitly provides it.
5. Clearly distinguish confirmed delay reasons (confirmed=true) from missing or inconclusive data (confirmed=false).
6. Keep answers concise, factual, and grounded only in tool outputs.`

// ErrForbidden is returned when the caller is not authorized to access the order.
var ErrForbidden = orders.ErrForbidden

// DataSource abstracts the database reads needed by the support tools.
type DataSource interface {
	GetTrackingOrder(ctx context.Context, orderID uuid.UUID) (repository.TrackingRecord, error)
	GetDelayFacts(ctx context.Context, orderID uuid.UUID) (repository.DelayFacts, error)
}

// Config configures the optional OpenAI-compatible AI provider.
type Config struct {
	APIKey     string
	BaseURL    string
	Model      string
	Timeout    time.Duration
	ETAConfig  tracking.ETAConfig
	HTTPClient *http.Client
}

// ToolCallRecord records a tool invocation executed to ground a support answer.
type ToolCallRecord struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// Response is the JSON response returned by POST /api/support/ask.
type Response struct {
	OrderID        string               `json:"order_id"`
	Question       string               `json:"question"`
	Answer         string               `json:"answer"`
	Mode           string               `json:"mode"`
	FallbackReason *string              `json:"fallback_reason"`
	Model          *string              `json:"model"`
	ToolCalls      []ToolCallRecord     `json:"tool_calls"`
	Snapshot       *tracking.Snapshot   `json:"snapshot"`
	Delay          *DelayClassification `json:"delay"`
}

// Service implements grounded order support using exactly two tool functions
// and a deterministic backend fallback when AI is unconfigured or unavailable.
type Service struct {
	data       DataSource
	apiKey     string
	baseURL    string
	model      string
	timeout    time.Duration
	etaCfg     tracking.ETAConfig
	httpClient *http.Client
}

func NewService(data DataSource, cfg Config) *Service {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultAIBaseURL
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultAIModel
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultAITimeout
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	return &Service{
		data:       data,
		apiKey:     strings.TrimSpace(cfg.APIKey),
		baseURL:    baseURL,
		model:      model,
		timeout:    timeout,
		etaCfg:     cfg.ETAConfig.WithDefaults(),
		httpClient: httpClient,
	}
}

// GetOrderSnapshot executes the get_order_snapshot(order_id) application tool after authorization.
func (s *Service) GetOrderSnapshot(
	ctx context.Context,
	actorID uuid.UUID,
	role auth.Role,
	orderID uuid.UUID,
) (tracking.Snapshot, error) {
	rec, err := s.data.GetTrackingOrder(ctx, orderID)
	if err != nil {
		return tracking.Snapshot{}, err
	}
	if !orders.CanAccess(actorID, role, rec.CustomerID, rec.RestaurantID, rec.AssignedRiderID) {
		return tracking.Snapshot{}, ErrForbidden
	}
	return rec.ToSnapshot(s.etaCfg), nil
}

// ClassifyDelayReason executes the classify_delay_reason(order_id) application tool after authorization.
func (s *Service) ClassifyDelayReason(
	ctx context.Context,
	actorID uuid.UUID,
	role auth.Role,
	orderID uuid.UUID,
) (DelayClassification, error) {
	facts, err := s.data.GetDelayFacts(ctx, orderID)
	if err != nil {
		return DelayClassification{}, err
	}
	if !orders.CanAccess(actorID, role, facts.CustomerID, facts.RestaurantID, facts.AssignedRiderID) {
		return DelayClassification{}, ErrForbidden
	}
	return ClassifyDelay(facts), nil
}

// Ask authorizes access to orderID and answers question using the configured AI provider's
// native tool/function calling API, falling back deterministically when unavailable.
func (s *Service) Ask(
	ctx context.Context,
	actorID uuid.UUID,
	role auth.Role,
	orderID uuid.UUID,
	question string,
) (Response, error) {
	question = strings.TrimSpace(question)
	if len([]rune(question)) > maxQuestionChars {
		return Response{}, fmt.Errorf("question must be at most %d characters", maxQuestionChars)
	}

	// Verify order existence and authorization before invoking any AI provider.
	snap, err := s.GetOrderSnapshot(ctx, actorID, role, orderID)
	if err != nil {
		return Response{}, err
	}

	if s.apiKey == "" {
		return s.fallbackResponse(ctx, actorID, role, orderID, question, &snap, nil, fallbackNotConfigured)
	}

	aiCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	resp, err := s.askWithAI(aiCtx, actorID, role, orderID, question)
	if err != nil {
		reason := fallbackProviderError
		if errors.Is(err, errMissingToolCalls) {
			reason = fallbackNoToolGrounding
		}
		return s.fallbackResponse(ctx, actorID, role, orderID, question, &snap, nil, reason)
	}
	return resp, nil
}

var errMissingToolCalls = errors.New("model did not call get_order_snapshot")

func (s *Service) fallbackResponse(
	ctx context.Context,
	actorID uuid.UUID,
	role auth.Role,
	orderID uuid.UUID,
	question string,
	snap *tracking.Snapshot,
	delay *DelayClassification,
	reason string,
) (Response, error) {
	var currentSnap tracking.Snapshot
	if snap != nil {
		currentSnap = *snap
	} else {
		var err error
		currentSnap, err = s.GetOrderSnapshot(ctx, actorID, role, orderID)
		if err != nil {
			return Response{}, err
		}
	}

	var currentDelay DelayClassification
	if delay != nil {
		currentDelay = *delay
	} else {
		var err error
		currentDelay, err = s.ClassifyDelayReason(ctx, actorID, role, orderID)
		if err != nil {
			return Response{}, err
		}
	}

	answer := formatFallbackAnswer(currentSnap, currentDelay)
	r := reason
	return Response{
		OrderID:        orderID.String(),
		Question:       question,
		Answer:         answer,
		Mode:           modeFallback,
		FallbackReason: &r,
		Model:          nil,
		ToolCalls: []ToolCallRecord{
			{Name: ToolGetOrderSnapshot, Arguments: map[string]any{"order_id": orderID.String()}},
			{Name: ToolClassifyDelay, Arguments: map[string]any{"order_id": orderID.String()}},
		},
		Snapshot: &currentSnap,
		Delay:    &currentDelay,
	}, nil
}

func formatFallbackAnswer(snap tracking.Snapshot, delay DelayClassification) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("Order %s is currently %s (payment: %s).", snap.OrderID, snap.Status, snap.PaymentStatus))

	if snap.AssignedRiderID == nil {
		parts = append(parts, "No rider is currently assigned.")
	} else if snap.RiderLocation == nil {
		parts = append(parts, fmt.Sprintf("Rider %s is assigned, but rider location is unavailable.", *snap.AssignedRiderID))
	} else {
		locText := fmt.Sprintf("Rider %s last reported location (%.5f, %.5f)", *snap.AssignedRiderID, snap.RiderLocation.Lat, snap.RiderLocation.Lng)
		if snap.RiderLocation.LastSeenAt != nil {
			locText += fmt.Sprintf(" at %s", snap.RiderLocation.LastSeenAt.UTC().Format(time.RFC3339))
		}
		parts = append(parts, locText+".")
	}

	if snap.ETA == nil {
		parts = append(parts, "ETA is currently unavailable.")
	} else {
		parts = append(parts, fmt.Sprintf("Estimated straight-line ETA is %d minutes (%.2f km at %.0f km/h plus %d min buffer).", snap.ETA.Minutes, snap.ETA.DistanceKM, snap.ETA.AvgSpeedKMH, snap.ETA.BufferMinutes))
	}

	if delay.Confirmed {
		parts = append(parts, fmt.Sprintf("Status note (%s): %s", delay.Reason, delay.Summary))
	} else {
		parts = append(parts, fmt.Sprintf("Status note (%s, not confirmed): %s", delay.Reason, delay.Summary))
	}

	return strings.Join(parts, " ")
}

// OpenAI-compatible Chat Completions request/response types.
type chatRequest struct {
	Model      string           `json:"model"`
	Messages   []chatMessage    `json:"messages"`
	Tools      []toolDefinition `json:"tools"`
	ToolChoice string           `json:"tool_choice,omitempty"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolDefinition struct {
	Type     string             `json:"type"`
	Function functionDefinition `json:"function"`
}

type functionDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
}

func supportToolDefinitions() []toolDefinition {
	orderIDSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"order_id": map[string]any{
				"type":        "string",
				"description": "UUID of the order being queried.",
			},
		},
		"required":             []string{"order_id"},
		"additionalProperties": false,
	}

	return []toolDefinition{
		{
			Type: "function",
			Function: functionDefinition{
				Name:        ToolGetOrderSnapshot,
				Description: "Fetch the real authorized order snapshot including order status, payment status, assigned rider, latest rider location, and straight-line ETA (or null if unavailable).",
				Parameters:  orderIDSchema,
			},
		},
		{
			Type: "function",
			Function: functionDefinition{
				Name:        ToolClassifyDelay,
				Description: "Classify any order delay deterministically from database facts and return a reason, whether it is confirmed, summary, and supporting evidence.",
				Parameters:  orderIDSchema,
			},
		},
	}
}

func (s *Service) askWithAI(
	ctx context.Context,
	actorID uuid.UUID,
	role auth.Role,
	orderID uuid.UUID,
	question string,
) (Response, error) {
	messages := []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: fmt.Sprintf("order_id: %s\nquestion: %s", orderID.String(), question)},
	}
	tools := supportToolDefinitions()

	var toolCalls []ToolCallRecord
	var snapshot *tracking.Snapshot
	var delay *DelayClassification

	for round := 0; round < maxToolCallRounds; round++ {
		choice, err := s.callProvider(ctx, chatRequest{
			Model:      s.model,
			Messages:   messages,
			Tools:      tools,
			ToolChoice: "auto",
		})
		if err != nil {
			return Response{}, err
		}

		if len(choice.ToolCalls) == 0 {
			if snapshot == nil {
				return Response{}, errMissingToolCalls
			}
			answer := strings.TrimSpace(choice.Content)
			if answer == "" {
				return Response{}, errors.New("empty AI answer")
			}
			model := s.model
			return Response{
				OrderID:        orderID.String(),
				Question:       question,
				Answer:         answer,
				Mode:           modeAI,
				FallbackReason: nil,
				Model:          &model,
				ToolCalls:      toolCalls,
				Snapshot:       snapshot,
				Delay:          delay,
			}, nil
		}

		messages = append(messages, choice)
		for _, tc := range choice.ToolCalls {
			resultJSON, rec, snapOut, delayOut := s.executeToolCall(ctx, actorID, role, orderID, tc.Function.Name, tc.Function.Arguments)
			toolCalls = append(toolCalls, rec)
			if snapOut != nil {
				snapshot = snapOut
			}
			if delayOut != nil {
				delay = delayOut
			}
			messages = append(messages, chatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    resultJSON,
			})
		}
	}

	return Response{}, errors.New("exceeded maximum tool call rounds")
}

func (s *Service) executeToolCall(
	ctx context.Context,
	actorID uuid.UUID,
	role auth.Role,
	authorizedOrderID uuid.UUID,
	name string,
	rawArgs string,
) (string, ToolCallRecord, *tracking.Snapshot, *DelayClassification) {
	var parsedArgs map[string]any
	_ = json.Unmarshal([]byte(rawArgs), &parsedArgs)
	if parsedArgs == nil {
		parsedArgs = map[string]any{}
	}
	rec := ToolCallRecord{Name: name, Arguments: parsedArgs}

	orderIDVal, _ := parsedArgs["order_id"].(string)
	parsedID, err := uuid.Parse(strings.TrimSpace(orderIDVal))
	if err != nil || parsedID == uuid.Nil {
		return marshalToolError("invalid_order_id", "order_id must be a valid UUID"), rec, nil, nil
	}
	if parsedID != authorizedOrderID {
		return marshalToolError("forbidden", "tool order_id must match the requested order"), rec, nil, nil
	}

	switch name {
	case ToolGetOrderSnapshot:
		snap, err := s.GetOrderSnapshot(ctx, actorID, role, parsedID)
		if err != nil {
			return marshalToolError("tool_error", "failed to fetch order snapshot"), rec, nil, nil
		}
		b, err := json.Marshal(snap)
		if err != nil {
			return marshalToolError("tool_error", "failed to encode order snapshot"), rec, nil, nil
		}
		return string(b), rec, &snap, nil

	case ToolClassifyDelay:
		cls, err := s.ClassifyDelayReason(ctx, actorID, role, parsedID)
		if err != nil {
			return marshalToolError("tool_error", "failed to classify delay reason"), rec, nil, nil
		}
		b, err := json.Marshal(cls)
		if err != nil {
			return marshalToolError("tool_error", "failed to encode delay classification"), rec, nil, nil
		}
		return string(b), rec, nil, &cls

	default:
		return marshalToolError("unknown_tool", "unsupported tool name"), rec, nil, nil
	}
}

func marshalToolError(code, msg string) string {
	b, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": msg,
		},
	})
	return string(b)
}

func (s *Service) callProvider(ctx context.Context, payload chatRequest) (chatMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return chatMessage{}, fmt.Errorf("encode AI request: %w", err)
	}

	endpoint := s.baseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return chatMessage{}, errors.New("failed to construct AI provider request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.apiKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		// Do not include raw url/header errors that could leak sensitive details.
		return chatMessage{}, errors.New("AI provider request failed")
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderBodyBytes))
	if err != nil {
		return chatMessage{}, errors.New("failed to read AI provider response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return chatMessage{}, fmt.Errorf("AI provider returned HTTP %d", resp.StatusCode)
	}

	var parsed chatResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return chatMessage{}, errors.New("failed to decode AI provider response")
	}
	if len(parsed.Choices) == 0 {
		return chatMessage{}, errors.New("AI provider returned no choices")
	}
	return parsed.Choices[0].Message, nil
}
