package docs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestOpenAPISpecAndDocsUI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/openapi.json", SpecHandler)
	r.GET("/docs", UIHandler)

	recSpec := httptest.NewRecorder()
	r.ServeHTTP(recSpec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if recSpec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /openapi.json, got %d", recSpec.Code)
	}
	if ct := recSpec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("expected JSON content type, got %q", ct)
	}

	var spec struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
		Info    struct{ Title string }    `json:"info"`
	}
	if err := json.Unmarshal(recSpec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("invalid openapi.json: %v", err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.0") {
		t.Fatalf("expected OpenAPI 3.0.x, got %q", spec.OpenAPI)
	}

	required := map[string][]string{
		"/health":                                  {"get"},
		"/api/eval/actors":                         {"post"},
		"/api/orders":                              {"post"},
		"/api/orders/{id}":                         {"get"},
		"/api/orders/{id}/status":                  {"post"},
		"/api/orders/{id}/track":                   {"get"},
		"/api/riders/{id}/location":                {"post"},
		"/api/riders/{id}/offers":                  {"get"},
		"/api/riders/{id}/offers/{offerId}/accept": {"post"},
		"/api/payments/webhook":                    {"post"},
		"/api/support/ask":                         {"post"},
	}

	for path, methods := range required {
		ops, ok := spec.Paths[path]
		if !ok {
			t.Fatalf("missing required path %q in openapi.json", path)
		}
		for _, m := range methods {
			if _, ok := ops[m]; !ok {
				t.Fatalf("missing required method %s %q in openapi.json", strings.ToUpper(m), path)
			}
		}
	}
	if len(spec.Paths) != len(required) {
		t.Fatalf("openapi.json contains unexpected extra paths: got %d, want %d", len(spec.Paths), len(required))
	}

	rawSpec := recSpec.Body.String()
	for _, toolName := range []string{"get_order_snapshot", "classify_delay_reason"} {
		if !strings.Contains(rawSpec, toolName) {
			t.Fatalf("openapi.json missing required AI tool name %q", toolName)
		}
	}

	recDocs := httptest.NewRecorder()
	r.ServeHTTP(recDocs, httptest.NewRequest(http.MethodGet, "/docs", nil))
	if recDocs.Code != http.StatusOK {
		t.Fatalf("expected 200 for /docs, got %d", recDocs.Code)
	}
	if ct := recDocs.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("expected HTML content type for /docs, got %q", ct)
	}
	if !strings.Contains(recDocs.Body.String(), "/openapi.json") {
		t.Fatalf("/docs HTML must reference /openapi.json")
	}
}
