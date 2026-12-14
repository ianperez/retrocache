package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ianperez/retrocache/internal/prewarm"
	"github.com/ianperez/retrocache/internal/provider"
	"github.com/ianperez/retrocache/internal/storage"
	"github.com/ianperez/retrocache/internal/upstream"
)

type healthResponse struct {
	Status    string `json:"status"`
	Database  string `json:"database"`
	Timestamp int64  `json:"timestamp"`
}

type statsResponse struct {
	Storage   *storage.StorageStats              `json:"storage"`
	Quota     upstream.QuotaSnapshot             `json:"quota"`
	Providers map[string]provider.ProviderStatus `json:"providers,omitempty"`
	Prewarm   *prewarm.TrickleStatus             `json:"prewarm,omitempty"`
}

type sweepResponse struct {
	ExpiredRowsPurged int64 `json:"expired_rows_purged"`
	BlobsEvicted      int   `json:"blobs_evicted"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, healthResponse{
			Status:    "degraded",
			Database:  "error",
			Timestamp: time.Now().UTC().Unix(),
		})
		return
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status:    "ok",
		Database:  "ok",
		Timestamp: time.Now().UTC().Unix(),
	})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.GetStorageStats(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	resp := statsResponse{
		Storage: st,
		Quota:   s.quota.Snapshot(),
	}
	if s.agg != nil {
		resp.Providers = s.agg.ProviderStats()
	}
	if s.trickle != nil {
		ts := s.trickle.Status()
		resp.Prewarm = &ts
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetCA(w http.ResponseWriter, r *http.Request) {
	caPath := filepath.Join(s.cfg.MITM.CADir, "retrocache-ca.crt")
	pemBytes, err := os.ReadFile(caPath)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "ca_not_found", "MITM Root CA certificate is not initialized (MITM mode is disabled)", 0)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="retrocache-ca.crt"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pemBytes)
}

func (s *Server) handleAdminSweep(w http.ResponseWriter, r *http.Request) {
	purged, err := s.store.PurgeExpired(r.Context(), time.Now().UTC())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "purge_failed", err.Error(), 0)
		return
	}
	evicted, err := s.cas.SweepLRU(r.Context(), s.flusher, s.cfg.Storage.MediaPolicies)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "sweep_failed", err.Error(), 0)
		return
	}
	writeJSON(w, http.StatusOK, sweepResponse{
		ExpiredRowsPurged: purged,
		BlobsEvicted:      evicted,
	})
}

func (s *Server) handleAdminPrewarmStart(w http.ResponseWriter, r *http.Request) {
	if s.trickle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "prewarm_unavailable", "trickle pre-warm manager is not initialized", 0)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req prewarm.TrickleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid prewarm payload: %v", err), 0)
		return
	}
	status, err := s.trickle.Start(req)
	if err != nil {
		if errors.Is(err, prewarm.ErrTrickleAlreadyRunning) {
			writeAPIError(w, http.StatusConflict, "already_running", err.Error(), 0)
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_request", err.Error(), 0)
		return
	}
	writeJSON(w, http.StatusAccepted, status)
}

func (s *Server) handleAdminPrewarmStatus(w http.ResponseWriter, r *http.Request) {
	if s.trickle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "prewarm_unavailable", "trickle pre-warm manager is not initialized", 0)
		return
	}
	writeJSON(w, http.StatusOK, s.trickle.Status())
}

func (s *Server) handleAdminPrewarmCancel(w http.ResponseWriter, r *http.Request) {
	if s.trickle == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "prewarm_unavailable", "trickle pre-warm manager is not initialized", 0)
		return
	}
	canceled := s.trickle.Cancel()
	writeJSON(w, http.StatusOK, map[string]any{
		"canceled": canceled,
		"status":   s.trickle.Status(),
	})
}
