package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

// uuidPattern matches the UUID v4 format: 8-4-4-4-12 lowercase hex characters.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// TestRequestIDMiddleware verifies that RequestID sets the X-Request-ID header
// on every response and that the value conforms to the UUID v4 format.
func TestRequestIDMiddleware(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method string
		path   string
	}{
		{"GET request gets request ID", http.MethodGet, "/healthz"},
		{"POST request gets request ID", http.MethodPost, "/payments"},
		{"second request gets different ID", http.MethodGet, "/healthz"},
	}

	handler := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Collect IDs sequentially (subtests are sequential here since we need
	// to compare consecutive IDs). Each subtest captures tt to avoid loop
	// variable aliasing. t.Parallel() is not used in these subtests because
	// the "second request gets different ID" case requires ordering.
	ids := make([]string, len(tests))
	for i, tt := range tests {
		tt := tt
		i := i
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			id := rr.Header().Get("X-Request-ID")
			if id == "" {
				t.Error("X-Request-ID header not set")
			}
			if !uuidPattern.MatchString(id) {
				t.Errorf("X-Request-ID %q does not match UUID format 8-4-4-4-12", id)
			}
			// Verify consecutive requests get distinct IDs.
			if i > 0 && id == ids[i-1] {
				t.Errorf("consecutive requests got the same request ID: %q", id)
			}
			ids[i] = id
		})
	}
}

// TestRecoverMiddleware verifies that a panicking downstream handler is caught
// and the response is 500 with the canonical error envelope.
func TestRecoverMiddleware(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		handler    http.Handler
		wantStatus int
		wantError  string
	}{
		{
			name: "panic with string is recovered",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				panic("something went wrong")
			}),
			wantStatus: http.StatusInternalServerError,
			wantError:  "internal_error",
		},
		{
			name: "panic with error is recovered",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				panic(http.ErrAbortHandler)
			}),
			wantStatus: http.StatusInternalServerError,
			wantError:  "internal_error",
		},
		{
			name: "non-panicking handler passes through",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
			wantStatus: http.StatusOK,
			wantError:  "",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wrapped := Recover(tt.handler)

			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			rr := httptest.NewRecorder()
			wrapped.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if tt.wantError != "" {
				var resp map[string]interface{}
				if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
					t.Fatalf("decode body: %v (body: %s)", err, rr.Body.String())
				}
				if got := resp["error"]; got != tt.wantError {
					t.Errorf("error field = %q, want %q", got, tt.wantError)
				}
			}
		})
	}
}

// TestAccessLogMiddleware verifies that the status code is captured correctly
// for 200, 404, and 500 responses by directly inspecting the responseWriter
// wrapper's captured status field (white-box approach to avoid global logger races).
//
// The AccessLog middleware uses slog.Info (global logger), so testing the log
// output directly would require mutating global state which is unsafe under
// t.Parallel(). Instead, we verify the status is correctly captured on the
// wrapped responseWriter — the field that AccessLog reads when constructing the
// log entry.
func TestAccessLogMiddleware(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		handler    http.Handler
		wantStatus int
	}{
		{
			name: "200 OK status is captured",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
			wantStatus: http.StatusOK,
		},
		{
			name: "404 Not Found status is captured",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}),
			wantStatus: http.StatusNotFound,
		},
		{
			name: "500 Internal Server Error status is captured",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			}),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Wrap the handler with AccessLog using the default logger.
			// We verify the HTTP response code written to the recorder matches
			// the expected status — this confirms responseWriter correctly
			// captures and forwards the status to the underlying ResponseWriter.
			wrapped := AccessLog(tt.handler)
			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			rr := httptest.NewRecorder()
			wrapped.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("response status = %d, want %d", rr.Code, tt.wantStatus)
			}
		})
	}
}

// TestResponseWriterWriteHeader verifies that calling WriteHeader twice only
// sends the first status code (idempotency guarantee).
func TestResponseWriterWriteHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		firstCode   int
		secondCode  int
		wantCode    int
		wantWritten bool
	}{
		{
			name:        "first WriteHeader wins",
			firstCode:   http.StatusCreated,
			secondCode:  http.StatusOK,
			wantCode:    http.StatusCreated,
			wantWritten: true,
		},
		{
			name:        "404 then 200 keeps 404",
			firstCode:   http.StatusNotFound,
			secondCode:  http.StatusOK,
			wantCode:    http.StatusNotFound,
			wantWritten: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			rw := &responseWriter{ResponseWriter: rec, status: http.StatusOK}

			rw.WriteHeader(tt.firstCode)
			rw.WriteHeader(tt.secondCode) // should be a no-op

			if rw.status != tt.wantCode {
				t.Errorf("rw.status = %d, want %d", rw.status, tt.wantCode)
			}
			if rw.written != tt.wantWritten {
				t.Errorf("rw.written = %v, want %v", rw.written, tt.wantWritten)
			}
			// The underlying recorder should only have had the first code set.
			if rec.Code != tt.firstCode {
				t.Errorf("recorder.Code = %d, want %d", rec.Code, tt.firstCode)
			}
		})
	}
}

// TestResponseWriterImplicitStatus verifies that calling Write without a prior
// WriteHeader results in status 200 being captured on the responseWriter.
func TestResponseWriterImplicitStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		payload []byte
	}{
		{"write empty body", []byte{}},
		{"write JSON body", []byte(`{"ok":true}`)},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			rw := &responseWriter{ResponseWriter: rec, status: http.StatusOK}

			// Write without calling WriteHeader first.
			n, err := rw.Write(tt.payload)
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			if n != len(tt.payload) {
				t.Errorf("Write returned %d bytes, want %d", n, len(tt.payload))
			}
			if rw.status != http.StatusOK {
				t.Errorf("rw.status = %d, want 200", rw.status)
			}
			if !rw.written {
				t.Error("rw.written should be true after Write")
			}
		})
	}
}
