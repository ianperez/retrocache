package api

import (
	"net/http"

	"github.com/ianperez/retrocache/internal/storage"
)

type systemsResponse struct {
	Systems []storage.SystemSummary `json:"systems"`
}

func (s *Server) handleListSystems(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListSystems(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "storage_error", err.Error(), 0)
		return
	}
	if list == nil {
		list = []storage.SystemSummary{}
	}
	writeJSONWithETag(w, r, http.StatusOK, systemsResponse{Systems: list})
}
