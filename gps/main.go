package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tus/tusd/v2/pkg/filelocker"
	"github.com/tus/tusd/v2/pkg/filestore"
	"github.com/tus/tusd/v2/pkg/handler"
)

const (
	maxGPSUpload     = 16 << 20
	maxMissionUpload = 80 << 20
	missionFormat    = "mission-v1"
)

var uploadPath = regexp.MustCompile(`^/([0-9a-f]{32})$`)

type server struct {
	uploads            http.Handler
	store              filestore.FileStore
	tokens             map[string]string
	hookURL, hookToken string
	client             *http.Client
}

type receiptResponse struct {
	http.ResponseWriter
	receive func(int64) bool
}

func (w receiptResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w receiptResponse) WriteHeader(status int) {
	if status == http.StatusNoContent {
		offset, err := strconv.ParseInt(w.Header().Get("Upload-Offset"), 10, 64)
		if err == nil && w.receive(offset) {
			w.Header().Set("GPS-Ingested-Offset", strconv.FormatInt(offset, 10))
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (s server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		s.uploads.ServeHTTP(w, r)
		return
	}
	probe := r.Header.Get("GPS-Probe")
	token := s.tokens[probe]
	auth := r.Header.Get("Authorization")
	if token == "" || !strings.HasPrefix(auth, "Bearer ") ||
		subtle.ConstantTimeCompare([]byte(token), []byte(strings.TrimPrefix(auth, "Bearer "))) != 1 {
		http.Error(w, "Invalid GPS credentials", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/" {
		format := r.Header.Get("Telemetry-Format")
		deferred := r.Header.Get("Upload-Defer-Length")
		length := r.Header.Get("Upload-Length")
		size, err := strconv.ParseInt(length, 10, 64)
		mission := format == missionFormat && deferred == "" && err == nil &&
			size > 0 && size <= maxMissionUpload
		gps := format == "" && deferred == "1" && length == ""
		if r.ContentLength != 0 || r.Header.Get("Upload-Concat") != "" || !(mission || gps) {
			http.Error(w, "Invalid telemetry upload creation", http.StatusBadRequest)
			return
		}
		metadata := "probe " + base64.StdEncoding.EncodeToString([]byte(probe))
		if mission {
			metadata += ",format " + base64.StdEncoding.EncodeToString([]byte(format))
		}
		r.Header.Set("Upload-Metadata", metadata)
		s.uploads.ServeHTTP(w, r)
		return
	}
	if !slices.Contains([]string{http.MethodHead, http.MethodPatch, http.MethodDelete}, r.Method) {
		http.Error(w, "Unsupported GPS upload operation", http.StatusMethodNotAllowed)
		return
	}
	match := uploadPath.FindStringSubmatch(r.URL.Path)
	if match == nil {
		http.NotFound(w, r)
		return
	}
	id := match[1]
	upload, err := s.store.GetUpload(r.Context(), id)
	if errors.Is(err, handler.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "Unable to load GPS upload", http.StatusServiceUnavailable)
		return
	}
	info, err := upload.GetInfo(r.Context())
	if err != nil {
		http.Error(w, "Unable to load GPS upload info", http.StatusServiceUnavailable)
		return
	}
	if info.MetaData["probe"] != probe {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPatch {
		format := info.MetaData["format"]
		if format != missionFormat && (r.ContentLength < 0 ||
			r.ContentLength > maxGPSUpload-info.Offset || r.Header.Get("Upload-Length") != "") {
			http.Error(w, "GPS upload exceeds the rolling limit", http.StatusRequestEntityTooLarge)
			return
		}
		w = receiptResponse{w, func(offset int64) bool {
			// A disconnected probe can recover this receipt with an empty PATCH.
			if format == missionFormat && offset != info.Size {
				return false
			}
			return s.ingest(context.WithoutCancel(r.Context()), id, probe, offset, format)
		}}
	}
	s.uploads.ServeHTTP(w, r)
}

type notice struct {
	ID     string `json:"id"`
	Probe  string `json:"probe"`
	Offset int64  `json:"offset"`
	Format string `json:"format,omitempty"`
}

func (s server) ingest(ctx context.Context, id, probe string, offset int64, format string) bool {
	payload, err := json.Marshal(notice{ID: id, Probe: probe, Offset: offset, Format: format})
	if err != nil {
		return false
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.hookURL, bytes.NewReader(payload))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+s.hookToken)
	response, err := s.client.Do(request)
	if err != nil {
		slog.Warn("GPS ingest request failed", "upload", id, "error", err)
		return false
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusNoContent {
		slog.Warn("GPS ingest was not acknowledged", "upload", id, "status", response.StatusCode)
		return false
	}
	return true
}

func newServer(root, hookURL, hookToken string, tokens map[string]string) (server, error) {
	if root == "" || hookURL == "" || hookToken == "" || len(tokens) == 0 {
		return server{}, fmt.Errorf("GPS upload root, hook URL, hook token, and probe tokens are required")
	}
	store := filestore.New(root)
	composer := handler.NewStoreComposer()
	store.UseIn(composer)
	filelocker.New(root).UseIn(composer)
	uploads, err := handler.NewHandler(handler.Config{
		BasePath: "/", StoreComposer: composer, MaxSize: maxMissionUpload,
		RespectForwardedHeaders: true,
		DisableDownload:         true,
	})
	if err != nil {
		return server{}, err
	}
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return server{uploads, store, tokens, hookURL, hookToken, client}, nil
}

func main() {
	var tokens map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("GPS_PROBE_TOKENS")), &tokens); err != nil {
		slog.Error("GPS_PROBE_TOKENS must be a JSON object mapping probes to tokens")
		os.Exit(1)
	}
	service, err := newServer(os.Getenv("GPS_UPLOAD_ROOT"), os.Getenv("GPS_HOOK_URL"), os.Getenv("GPS_HOOK_TOKEN"), tokens)
	if err != nil {
		slog.Error("Configure GPS tusd", "error", err)
		os.Exit(1)
	}
	address := os.Getenv("GPS_LISTEN_ADDR")
	if address == "" {
		address = ":7000"
	}
	httpServer := &http.Server{Addr: address, Handler: service, ReadHeaderTimeout: 5 * time.Second}
	slog.Error("GPS tusd stopped", "error", httpServer.ListenAndServe())
	os.Exit(1)
}
