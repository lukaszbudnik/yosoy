package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// assertJSONContentType verifies the recorded response carries the JSON Content-Type header
func assertJSONContentType(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	res := rr.Result()
	defer res.Body.Close()
	assert.Equal(t, jsonContentType, res.Header.Get("Content-Type"))
}

func TestHandler(t *testing.T) {
	// Reset counter to ensure test isolation
	counter.Store(0)

	os.Setenv("YOSOY_SHOW_ENVS", "true")
	os.Setenv("YOSOY_SHOW_FILES", ".gitignore,/file/does/not/exist")

	req, err := http.NewRequest("GET", "https://example.org/sample/path?one=jeden&two=dwa", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(handler)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)

	var response response
	json.Unmarshal(buf.Bytes(), &response)

	// test response
	assert.Equal(t, int64(1), response.Counter)
	assert.Equal(t, "example.org", response.Host)
	assert.Equal(t, "GET", response.Method)
	assert.Equal(t, "https", response.Scheme)
	assert.Equal(t, "HTTP/1.1", response.Proto)
	assert.Equal(t, "https://example.org/sample/path?one=jeden&two=dwa", response.URL)
	assert.NotEmpty(t, response.EnvVariables)
	assert.NotEmpty(t, response.Files[".gitignore"])

	// test cors
	assert.Contains(t, result.Header["Access-Control-Allow-Origin"], "*")

	// test content-type
	assertJSONContentType(t, rr)
}

// write test for request /_/yosoy/ping without any query parameters, the request should return bad request 400 error and return JSON error about missing hostname parameter
func TestHandlerPingNoParameters(t *testing.T) {
	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusBadRequest {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusBadRequest)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)

	var response errorResponse
	json.Unmarshal(buf.Bytes(), &response)

	// test response
	assert.Equal(t, "hostname is empty", response.Error)

	// test content-type
	assertJSONContentType(t, rr)
}

// write test for request /_/yosoy/ping with h parameter, the request should return bad request 400 error and return JSON error about port is empty
func TestHandlerPingWithHostname(t *testing.T) {
	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping?h=example.org", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusBadRequest {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusBadRequest)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)

	var response errorResponse
	json.Unmarshal(buf.Bytes(), &response)

	// test response
	assert.Equal(t, "port is empty", response.Error)
	assertJSONContentType(t, rr)
}

// write test for request /_/yosoy/ping with h=127.0.0.1 parameter and p=8123 parameter, the request should return bad request 400 error and return JSON error about tcp connection issue
func TestHandlerPingWithHostnameAndPort(t *testing.T) {
	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping?h=127.0.0.1&p=8123", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusInternalServerError {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusInternalServerError)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)

	var response errorResponse
	json.Unmarshal(buf.Bytes(), &response)

	// test response
	assert.Equal(t, "dial tcp 127.0.0.1:8123: connect: connection refused", response.Error)
	assertJSONContentType(t, rr)
}

// write test for request /_/yosoy/ping with h=127.0.0.1 parameter and p=8123 parameter, the request should return 200 ok and return JSON with message ping succeeded
func TestHandlerPingWithHostnameAndPortSuccess(t *testing.T) {

	// create tcp process to listen on port 8123
	listener, err := net.Listen("tcp", "localhost:8123")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping?h=127.0.0.1&p=8123", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)

	var response successResponse
	json.Unmarshal(buf.Bytes(), &response)

	// test response
	assert.Equal(t, "ping succeeded", response.Message)

	// test content-type
	assertJSONContentType(t, rr)
}

// write test for request /_/yosoy/ping?h=127.0.0.1&p=8123&n=qwq, the request should return 500 internal server error and return JSON with error "dial qwq: unknown network qwq"
func TestHandlerPingWithHostnameAndPortAndNetwork(t *testing.T) {

	// create tcp process to listen on port 8123
	listener, err := net.Listen("tcp", "localhost:8123")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping?h=127.0.0.1&p=8123&n=qwq", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusInternalServerError {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusInternalServerError)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)
	var response errorResponse
	json.Unmarshal(buf.Bytes(), &response)
	// test response
	assert.Equal(t, "dial qwq: unknown network qwq", response.Error)
	assertJSONContentType(t, rr)
}

// write test for preflight HTTP Options request, verify that all headers are set
func TestHandlerPreflight(t *testing.T) {
	req, err := http.NewRequest("OPTIONS", "https://example.org/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(preflight)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)

	// test response
	assert.Equal(t, "*", result.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "*", result.Header.Get("Access-Control-Allow-Methods"))
	assert.Equal(t, "*", result.Header.Get("Access-Control-Allow-Headers"))
	assert.Equal(t, "true", result.Header.Get("Access-Control-Allow-Credentials"))
	assert.Equal(t, "600", result.Header.Get("Access-Control-Max-Age"))
	assert.Equal(t, "*", result.Header.Get("Access-Control-Expose-Headers"))
}

// write test for request /_/yosoy/ping?h=127.0.0.1&p=8123&n=tcp&t=5, the request should return 200 ok and return JSON with message "ping succeeded"
func TestHandlerPingWithHostnameAndPortAndNetworkAndTimeout(t *testing.T) {

	// create tcp process to listen on port 8123
	listener, err := net.Listen("tcp", "localhost:8123")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping?h=127.0.0.1&p=8123&n=tcp&t=5", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)
	var response successResponse
	json.Unmarshal(buf.Bytes(), &response)
	// test response
	assert.Equal(t, "ping succeeded", response.Message)
	assertJSONContentType(t, rr)
}

// write test for request /_/yosoy/ping?h=127.0.0.1&p=8123&n=tcp&t=invalid, the request should return 400 bad request and return JSON with error "timeout is invalid"
func TestHandlerPingWithHostnameAndPortAndNetworkAndTimeoutInvalid(t *testing.T) {

	// create tcp process to listen on port 8123
	listener, err := net.Listen("tcp", "localhost:8123")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	req, err := http.NewRequest("GET", "https://example.org/_/yosoy/ping?h=127.0.0.1&p=8123&n=tcp&t=invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "*/*")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusBadRequest {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusBadRequest)
	}

	result := rr.Result()
	buf := new(bytes.Buffer)
	buf.ReadFrom(result.Body)
	var response errorResponse
	json.Unmarshal(buf.Bytes(), &response)
	// test response
	assert.Equal(t, "timeout is invalid", response.Error)
	assertJSONContentType(t, rr)
}

// TestHandlerConcurrentRequests issues N parallel requests and verifies no race and final counter == N
func TestHandlerConcurrentRequests(t *testing.T) {
	counter.Store(0)
	t.Setenv("YOSOY_SHOW_ENVS", "")
	t.Setenv("YOSOY_SHOW_FILES", "")

	const N = 100
	responses := make([]response, N)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		i := i
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodGet, "https://example.org/test", nil)
			rr := httptest.NewRecorder()
			handler(rr, req)

			if status := rr.Code; status != http.StatusOK {
				t.Errorf("handler returned status %v, want %v", status, http.StatusOK)
				return
			}

			var resp response
			if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
				t.Errorf("failed to decode response: %v", err)
				return
			}
			responses[i] = resp
		}()
	}

	close(start)
	wg.Wait()

	finalCount := counter.Load()
	assert.Equal(t, int64(N), finalCount)

	// Verify unique counter values 1..N
	seen := make(map[int64]bool)
	for _, resp := range responses {
		if resp.Counter < 1 || resp.Counter > N {
			t.Errorf("counter %d out of range [1, %d]", resp.Counter, N)
		}
		if seen[resp.Counter] {
			t.Errorf("duplicate counter value %d", resp.Counter)
		}
		seen[resp.Counter] = true
	}
	assert.Equal(t, N, len(seen))
}

// TestPingEndpointDisabled verifies ping returns 403 when YOSOY_PING_ENABLED=false
func TestPingEndpointDisabled(t *testing.T) {
	os.Setenv("YOSOY_PING_ENABLED", "false")
	defer os.Unsetenv("YOSOY_PING_ENABLED")

	req, err := http.NewRequest("GET", "http://example.org/_/yosoy/ping?h=google.com&p=80", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusForbidden, rr.Code)

	var response errorResponse
	json.Unmarshal(rr.Body.Bytes(), &response)
	assert.Equal(t, "ping endpoint is disabled", response.Error)
}

// TestPingAllowListHostname verifies only allowed hosts can be pinged
func TestPingAllowListHostname(t *testing.T) {
	os.Setenv("YOSOY_PING_ALLOW", "google.com,github.com")
	defer os.Unsetenv("YOSOY_PING_ALLOW")

	// Allowed host
	req, _ := http.NewRequest("GET", "http://example.org/_/yosoy/ping?h=google.com&p=80", nil)
	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)
	handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)

	// Disallowed host
	req, _ = http.NewRequest("GET", "http://example.org/_/yosoy/ping?h=evil.com&p=80", nil)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)

	var response errorResponse
	json.Unmarshal(rr.Body.Bytes(), &response)
	assert.Equal(t, "target not in allow-list", response.Error)
}

// TestPingAllowListCIDR verifies CIDR-based allow-list
func TestPingAllowListCIDR(t *testing.T) {
	os.Setenv("YOSOY_PING_ALLOW", "127.0.0.0/8")
	defer os.Unsetenv("YOSOY_PING_ALLOW")

	// Should allow 127.0.0.1
	req, _ := http.NewRequest("GET", "http://example.org/_/yosoy/ping?h=127.0.0.1&p=80", nil)
	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(ping)
	handler.ServeHTTP(rr, req)

	// Will fail connection but should pass allow-list check (not 403)
	assert.NotEqual(t, http.StatusForbidden, rr.Code)
}
