package settings

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
)

const delegatedUserHeader = "X-Everest-User"

type Handler struct {
	service *Service
	err     error
}

func NewHandler(service *Service, unavailable error) *Handler {
	return &Handler{service: service, err: unavailable}
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/settings/storage", h.get)
	mux.HandleFunc("POST /api/settings/storage", h.save)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeSettingsError(w, http.StatusServiceUnavailable, h.err)
		return
	}
	state, err := h.service.Get(r.Context(), r.Header.Get(delegatedUserHeader))
	if err != nil {
		writeSettingsFailure(w, err)
		return
	}
	writeSettingsJSON(w, http.StatusOK, state)
}

func (h *Handler) save(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeSettingsError(w, http.StatusServiceUnavailable, h.err)
		return
	}
	var request SaveRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil && !errors.Is(err, io.EOF) {
		writeSettingsError(w, http.StatusBadRequest, err)
		return
	}
	if err := h.service.Save(r.Context(), r.Header.Get(delegatedUserHeader), request); err != nil {
		writeSettingsFailure(w, err)
		return
	}
	writeSettingsJSON(w, http.StatusAccepted, map[string]any{"restarting": true})
}

func writeSettingsFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errUnauthorized):
		writeSettingsError(w, http.StatusUnauthorized, err)
	case errors.Is(err, errForbidden):
		writeSettingsError(w, http.StatusForbidden, err)
	case errors.Is(err, errBadRequest):
		writeSettingsError(w, http.StatusBadRequest, err)
	default:
		log.Printf("storage settings: %v", err)
		writeSettingsError(w, http.StatusInternalServerError, errors.New("storage settings failed"))
	}
}

func writeSettingsError(w http.ResponseWriter, status int, err error) {
	message := http.StatusText(status)
	if err != nil {
		message = err.Error()
	}
	writeSettingsJSON(w, status, map[string]string{"error": message})
}

func writeSettingsJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("encode storage settings response: %v", err)
	}
}
