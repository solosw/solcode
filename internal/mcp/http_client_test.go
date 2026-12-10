package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHeaderHTTPClientStreamLifetime(t *testing.T) {
	for _, headers := range []map[string]string{nil, {"Authorization": "Bearer test"}} {
		t.Run(headers["Authorization"], func(t *testing.T) {
			release := make(chan struct{})
			stopped := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(stopped)
				if got := r.Header.Get("Authorization"); got != headers["Authorization"] {
					t.Errorf("Authorization = %q", got)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: second\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			client := newHeaderHTTPClient(headers)
			defer client.CloseIdleConnections()
			if client.Timeout != 0 {
				t.Fatalf("global timeout = %v", client.Timeout)
			}
			transport := client.Transport.(*headerRoundTripper)
			if transport.timeout != defaultMCPHTTPTimeout {
				t.Fatalf("request timeout = %v", transport.timeout)
			}
			transport.timeout = 30 * time.Millisecond
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			first := make([]byte, len("data: first\n\n"))
			if _, err := io.ReadFull(response.Body, first); err != nil {
				t.Fatal(err)
			}
			select {
			case <-time.After(3 * transport.timeout):
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			close(release)
			second := make([]byte, len("data: second\n\n"))
			if _, err := io.ReadFull(response.Body, second); err != nil {
				t.Fatalf("SSE did not survive request timeout: %v", err)
			}
			cancel()
			if _, err := response.Body.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
				t.Fatalf("read after cancel: %v", err)
			}
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("GET cancellation did not reach server")
			}
		})
	}
}

func TestHeaderHTTPClientNonGETTimeout(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		for _, stream := range []bool{false, true} {
			name := method
			if stream {
				name += "/response body"
			} else {
				name += "/response headers"
			}
			t.Run(name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: started\n\n")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				defer server.Close()
				client := newHeaderHTTPClient(nil)
				defer client.CloseIdleConnections()
				client.Transport.(*headerRoundTripper).timeout = 30 * time.Millisecond
				request, err := http.NewRequestWithContext(t.Context(), method, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				response, err := client.Do(request)
				if err == nil {
					defer response.Body.Close()
					_, err = io.ReadAll(response.Body)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("request timeout: %v", err)
				}
			})
		}
	}
}

type captureHTTPContext struct{ context context.Context }

func (r *captureHTTPContext) RoundTrip(request *http.Request) (*http.Response, error) {
	r.context = request.Context()
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("done")), Request: request}, nil
}

func TestHeaderHTTPClientReleasesRequestTimer(t *testing.T) {
	for _, readBody := range []bool{false, true} {
		t.Run(map[bool]string{false: "Close", true: "EOF"}[readBody], func(t *testing.T) {
			base := &captureHTTPContext{}
			transport := &headerRoundTripper{base: base, timeout: time.Minute}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/mcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if _, ok := base.context.Deadline(); !ok {
				t.Fatal("non-GET missing deadline")
			}
			if readBody {
				_, err = io.ReadAll(response.Body)
			} else {
				err = response.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(base.context.Err(), context.Canceled) {
				t.Fatalf("request timer retained after response: %v", base.context.Err())
			}
		})
	}
}
