package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
)

const PING_DEFAULT_TIMEOUT = 10
const PING_DEFAULT_NETWORK = "tcp"
const jsonContentType = "application/json; charset=utf-8"

type response struct {
	Host         string              `json:"host"`
	Proto        string              `json:"proto"`
	Method       string              `json:"method"`
	Scheme       string              `json:"scheme"`
	RequestURI   string              `json:"requestUri"`
	URL          string              `json:"url"`
	RemoteAddr   string              `json:"remoteAddr"`
	Counter      int64               `json:"counter"`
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

var counter atomic.Int64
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

	response.Counter = counter.Add(1)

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

	writeJSON(w, http.StatusOK, response)
}

func ping(w http.ResponseWriter, req *http.Request) {
	handlePing(w, req, defaultPingDialer)
}

func handlePing(w http.ResponseWriter, req *http.Request, dialer *pingDialer) {
	// Check if ping endpoint is enabled
	if !isPingEnabled() {
		writeJSON(w, http.StatusForbidden, &errorResponse{"ping endpoint is disabled"})
		return
	}

	// get and validate h, p, n, t parameters before checking allow-list
	query := req.URL.Query()
	hostname := normalizePingHost(query.Get("h"))
	port := query.Get("p")
	network := query.Get("n")
	timeoutString := query.Get("t")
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
	// check if timeoutString is a valid positive int64, return HTTP BadRequest when invalid
	if timeoutString != "" {
		timeoutInt, err := strconv.ParseInt(timeoutString, 10, 64)
		if err != nil || timeoutInt <= 0 {
			writeJSON(w, http.StatusBadRequest, &errorResponse{"timeout is invalid"})
			return
		}
		timeout = timeoutInt
	}

	// if network is empty set default to tcp
	if network == "" {
		network = PING_DEFAULT_NETWORK
	}

	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(timeout)*time.Second)
	defer cancel()

	// Enforce allow-list if configured (resolving CIDR targets once and dialing pinned IPs)
	allow := parsePingAllowList(os.Getenv("YOSOY_PING_ALLOW"))
	if allow.configured && !allow.hostAllowed(hostname) {
		addrs, forbidden := dialer.resolveAllowedAddrs(ctx, hostname, network, allow)
		if forbidden || len(addrs) == 0 {
			writeJSON(w, http.StatusForbidden, &errorResponse{"target not in allow-list"})
			return
		}
		if err := dialer.dialPinned(ctx, addrs, network, port); err != nil {
			writeJSON(w, http.StatusInternalServerError, &errorResponse{err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, &successResponse{"ping succeeded"})
		return
	}

	// ping the hostname and port via dialer.dialContext so req.Context() cancellation is honored
	conn, err := dialer.dialContext(ctx, network, net.JoinHostPort(hostname, port))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, &errorResponse{err.Error()})
		return
	}
	conn.Close()

	// return HTTP OK
	writeJSON(w, http.StatusOK, &successResponse{"ping succeeded"})
}

func remoteAddrWithoutPort(req *http.Request) string {
	remoteAddr := req.RemoteAddr
	if index := strings.LastIndex(remoteAddr, ":"); index > 0 {
		remoteAddr = remoteAddr[0:index]
	}
	return remoteAddr
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", jsonContentType)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil && !errors.Is(err, http.ErrBodyNotAllowed) {
		log.Printf("Could not write JSON response: %v\n", err)
	}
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
