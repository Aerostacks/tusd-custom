package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCommittedGPSPatchAndRetry(t *testing.T) {
	root := t.TempDir()
	available := make(chan bool, 4)
	available <- false
	available <- true
	available <- true
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event notice
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		data, err := os.ReadFile(filepath.Join(root, event.ID))
		if err != nil || int64(len(data)) != event.Offset || event.Probe != "probe" {
			t.Errorf("hook saw uncommitted data or wrong identity: %v, %v", event, err)
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer hook" {
			t.Error("missing hook authorization")
		}
		if <-available {
			w.WriteHeader(204)
		} else {
			w.WriteHeader(503)
		}
	}))
	defer hook.Close()

	service, err := newServer(root, hook.URL, "hook", map[string]string{"probe": "token", "other": "different"})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(service)
	defer endpoint.Close()
	call := func(method, url, probe, token, offset string, data []byte) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, url, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("GPS-Probe", probe)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Tus-Resumable", "1.0.0")
		if method == "POST" {
			req.Header.Set("Upload-Defer-Length", "1")
		}
		if method == "PATCH" {
			req.Header.Set("Upload-Offset", offset)
			req.Header.Set("Content-Type", "application/offset+octet-stream")
		}
		res, err := endpoint.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res
	}
	res := call("POST", endpoint.URL+"/", "probe", "token", "", nil)
	if res.StatusCode != 201 {
		t.Fatalf("create returned %d", res.StatusCode)
	}
	url := res.Header.Get("Location")
	res = call("HEAD", url, "other", "different", "", nil)
	if res.StatusCode != 404 {
		t.Fatalf("another probe can access the upload: %d", res.StatusCode)
	}
	res = call("PATCH", url, "probe", "token", "0", []byte("first"))
	if res.StatusCode != 204 || res.Header.Get("GPS-Ingested-Offset") != "" {
		t.Fatalf("storage without database commit must have no ingest receipt: %+v", res)
	}
	res = call("PATCH", url, "probe", "token", "0", []byte("first"))
	if res.StatusCode != 409 {
		t.Fatalf("duplicate append must cause an offset conflict: %d", res.StatusCode)
	}
	res = call("PATCH", url, "probe", "token", "5", nil)
	if res.StatusCode != 204 || res.Header.Get("GPS-Ingested-Offset") != "5" {
		t.Fatalf("empty retry did not recover the receipt: %+v", res)
	}
	res = call("PATCH", url, "probe", "token", "5", []byte("second"))
	if res.StatusCode != 204 || res.Header.Get("GPS-Ingested-Offset") != "11" {
		t.Fatalf("second append did not commit on the same resource: %+v", res)
	}
}
