package main

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
)

const PING_DEFAULT_TIMEOUT = 10
const PING_DEFAULT_NETWORK = "tcp"

type response struct {
	Host         string              `json:"host"`
	Proto        string              `json:"proto"`
	Method       string              `json:"method"`
	Scheme       string              `json:"scheme"`
	RequestURI   string              `json:"requestUri"`
	URL          string              `json:"url"`
	RemoteAddr   string              `json:"remoteAddr"`
	Counter      int                 `json:"counter"`
	Headers      map[string][]string `json:"headers"`
	Hostname     string              `json:"hostname"`
	EnvVariables []string            `json:"envVariables,omitempty"`
	Files        map[string]string   `json:"files,omitempty"`
}

type errorResponse struct {
	Error string `json:"error"`
}

type successResponse struct {
	Message string `json:"message"`
}

var counter = 0
var hostname = os.Getenv("HOSTNAME")

func preflight(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Allow-Credentials", "true")
	w.Header().Set("Access-Control-Expose-Headers", "*")
	w.Header().Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusOK)
}

func handler(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	showEnvs := os.Getenv("YOSOY_SHOW_ENVS")
	showFiles := os.Getenv("YOSOY_SHOW_FILES")

	response := &response{}

	counter++
	response.Counter = counter

	remoteAddr := remoteAddrWithoutPort(req)
	response.RemoteAddr = remoteAddr

	response.RequestURI = req.RequestURI
	response.Host = req.Host
	response.Proto = req.Proto
	response.Method = req.Method
	response.Scheme = req.URL.Scheme
	response.Headers = req.Header
	response.URL = req.URL.String()

	response.Hostname = hostname

	if strings.ToLower(showEnvs) == "true" || strings.ToLower(showEnvs) == "yes" || strings.ToLower(showEnvs) == "on" || showEnvs == "1" {
		response.EnvVariables = os.Environ()
	}
	if len(showFiles) > 0 {
		response.Files = make(map[string]string)
		files := strings.Split(showFiles, ",")
		for _, file := range files {
			bytes, err := os.ReadFile(file)
			if err != nil {
				log.Printf("Could not read file %v: %v\n", file, err)
				continue
			}
			contents := string(bytes)
			response.Files[file] = contents
		}
	}

	w.Header().Add("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(response)
}

func ping(w http.ResponseWriter, req *http.Request) {
	handlePing(w, req, defaultPingAnalyzer)
}

func handlePing(w http.ResponseWriter, req *http.Request, analyzer *pingAnalyzer) {
	// Check if ping endpoint is enabled
	pingEnabled := os.Getenv("YOSOY_PING_ENABLED")
	if strings.ToLower(pingEnabled) == "false" || pingEnabled == "0" {
		writeJSON(w, http.StatusForbidden, &errorResponse{"ping endpoint is disabled"})
		return
	}

	// get h, p, n, t, detail, tls, sni parameters from query string
	query := req.URL.Query()
	hostname := query.Get("h")
	port := query.Get("p")
	network := query.Get("n")
	timeoutString := query.Get("t")
	detailString := query.Get("detail")
	tlsString := query.Get("tls")
	sni := strings.TrimSpace(query.Get("sni"))
	var timeout int64 = PING_DEFAULT_TIMEOUT

	// return HTTP BadRequest when hostname is empty
	if hostname == "" {
		writeJSON(w, http.StatusBadRequest, &errorResponse{"hostname is empty"})
		return
	}
	// return HTTP BadRequest when port is empty
	if port == "" {
		writeJSON(w, http.StatusBadRequest, &errorResponse{"port is empty"})
		return
	}
	// check if timeoutString is a valid int64 within [1, pingMaxTimeoutSeconds]
	if timeoutString != "" {
		timeoutInt, err := strconv.ParseInt(timeoutString, 10, 64)
		if err != nil || timeoutInt <= 0 {
			writeJSON(w, http.StatusBadRequest, &errorResponse{"timeout is invalid"})
			return
		}
		if timeoutInt > pingMaxTimeoutSeconds {
			writeJSON(w, http.StatusBadRequest, &errorResponse{"timeout exceeds maximum of 60 seconds"})
			return
		}
		timeout = timeoutInt
	}

	detail, ok := parseBoolQueryParam(detailString)
	if !ok {
		writeJSON(w, http.StatusBadRequest, &errorResponse{"detail is invalid"})
		return
	}
	useTLS, ok := parseBoolQueryParam(tlsString)
	if !ok {
		writeJSON(w, http.StatusBadRequest, &errorResponse{"tls is invalid"})
		return
	}
	if useTLS {
		detail = true
	}

	// if network is empty set default to tcp
	if network == "" {
		network = PING_DEFAULT_NETWORK
	}

	if sni != "" && !useTLS {
		writeJSON(w, http.StatusBadRequest, &errorResponse{"sni requires tls=true"})
		return
	}
	if useTLS && !isTCPNetwork(network) {
		writeJSON(w, http.StatusBadRequest, &errorResponse{"tls requires a tcp network"})
		return
	}

	allow := parsePingAllowList(os.Getenv("YOSOY_PING_ALLOW"))

	if detail {
		opts := pingOptions{
			Host:    hostname,
			Port:    port,
			Network: network,
			Timeout: time.Duration(timeout) * time.Second,
			Detail:  true,
			TLS:     useTLS,
			SNI:     sni,
		}
		report, forbidden := analyzer.analyze(req.Context(), opts, allow)
		if forbidden {
			writeJSON(w, http.StatusForbidden, &errorResponse{"target not in allow-list"})
			return
		}
		if !report.OK {
			writeJSON(w, http.StatusInternalServerError, report)
			return
		}
		writeJSON(w, http.StatusOK, report)
		return
	}

	// Legacy mode: enforce allow-list (resolving CIDR targets once to prevent DNS rebinding)
	if allow.configured && !allow.hostAllowed(hostname) {
		ctx, cancel := context.WithTimeout(req.Context(), time.Duration(timeout)*time.Second)
		defer cancel()
		ips, _, forbidden, _ := analyzer.resolveAndCheckAllow(ctx, hostname, network, allow)
		if forbidden || len(ips) == 0 {
			writeJSON(w, http.StatusForbidden, &errorResponse{"target not in allow-list"})
			return
		}
		var dialErr error
		maxAttempts := min(len(ips), pingMaxConnectIPs)
		for i := 0; i < maxAttempts; i++ {
			attemptCtx, attemptCancel := attemptContext(ctx, maxAttempts-i)
			conn, err := analyzer.dialContext(attemptCtx, network, net.JoinHostPort(ips[i].String(), port))
			attemptCancel()
			if err == nil {
				conn.Close()
				writeJSON(w, http.StatusOK, &successResponse{"ping succeeded"})
				return
			}
			dialErr = err
			if ctx.Err() != nil {
				break
			}
		}
		writeJSON(w, http.StatusInternalServerError, &errorResponse{dialErr.Error()})
		return
	}

	// ping the hostname and port
	err := pingHost(hostname, port, network, timeout)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, &errorResponse{err.Error()})
		return
	}
	// return HTTP OK
	writeJSON(w, http.StatusOK, &successResponse{"ping succeeded"})
}

func pingHost(hostname, port, network string, timeout int64) error {
	// create timeoutDuration variable of Duration type using timeout as the value in seconds
	timeoutDuration := time.Duration(timeout) * time.Second

	// open a socket to hostname and port
	conn, err := net.DialTimeout(network, net.JoinHostPort(hostname, port), timeoutDuration)
	if err != nil {
		return err
	}
	// close the socket
	conn.Close()
	return nil
}

func remoteAddrWithoutPort(req *http.Request) string {
	remoteAddr := req.RemoteAddr
	if index := strings.LastIndex(remoteAddr, ":"); index > 0 {
		remoteAddr = remoteAddr[0:index]
	}
	return remoteAddr
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func main() {
	log.Printf("yosoy is up %v\n", hostname)

	r := mux.NewRouter()

	r.Handle("/favicon.ico", r.NotFoundHandler)
	r.HandleFunc("/_/yosoy/ping", ping).Methods(http.MethodGet)
	r.PathPrefix("/").HandlerFunc(preflight).Methods(http.MethodOptions)
	r.PathPrefix("/").HandlerFunc(handler).Methods(http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete, http.MethodConnect, http.MethodHead, http.MethodTrace)

	loggingRouter := handlers.CombinedLoggingHandler(os.Stdout, r)
	proxyRouter := handlers.ProxyHeaders(loggingRouter)
	recoveryRouter := handlers.RecoveryHandler()(proxyRouter)

	http.ListenAndServe(":80", recoveryRouter)
}
