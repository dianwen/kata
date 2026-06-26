// Package api is the HTTP layer: JSON in/out, validation errors to status
// codes, nothing else. All logic lives in the manager.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/coder/websocket"

	"github.com/dianwen/kata/server/apitypes"
	"github.com/dianwen/kata/server/manager"
)

// Handler returns the kata-server HTTP API.
func Handler(m *manager.Manager) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/instances", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.CreateInstanceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		inst, err := m.Create(&req)
		if err != nil {
			if errors.Is(err, manager.ErrNameTaken) {
				writeError(w, http.StatusConflict, err.Error())
			} else {
				writeError(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		slog.Info("instance accepted", "instance", inst.Name, "id", inst.ID, "environment", inst.Environment)
		writeJSON(w, http.StatusAccepted, inst)
	})

	mux.HandleFunc("POST /v1/instances/{id}/ports", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.ExposePortRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		inst, err := m.ExposePort(r.PathValue("id"), req.Port)
		if err != nil {
			if errors.Is(err, manager.ErrNoSuchInstance) {
				writeError(w, http.StatusNotFound, err.Error())
			} else {
				writeError(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		slog.Info("port exposed", "instance", inst.Name, "id", inst.ID, "ip", inst.IP, "port", req.Port)
		writeJSON(w, http.StatusOK, inst)
	})

	mux.HandleFunc("POST /v1/instances/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.ExecRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
		// Deliberately no request logging here: exec env may carry
		// credentials (the manager logs command + exit code only).
		res, err := m.Exec(r.Context(), r.PathValue("id"), &req)
		if err != nil {
			switch {
			case errors.Is(err, manager.ErrNoSuchInstance):
				writeError(w, http.StatusNotFound, err.Error())
			case errors.Is(err, manager.ErrAgentUnavailable):
				writeError(w, http.StatusBadGateway, err.Error())
			default:
				writeError(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	// Streaming exec: WebSocket to the CLI, vsock to the guest agent, and a
	// dumb byte relay in between. The session protocol (JSON header line +
	// frames; docs/environments.md §5) is end-to-end between CLI and agent —
	// the server never parses it, so env in the header stays unlogged.
	mux.HandleFunc("GET /v1/instances/{id}/exec/stream", func(w http.ResponseWriter, r *http.Request) {
		// Dial the agent before upgrading so failures map to plain HTTP
		// status codes the CLI already understands.
		guest, guestR, err := m.ExecStream(r.Context(), r.PathValue("id"))
		if err != nil {
			switch {
			case errors.Is(err, manager.ErrNoSuchInstance):
				writeError(w, http.StatusNotFound, err.Error())
			case errors.Is(err, manager.ErrAgentUnavailable):
				writeError(w, http.StatusBadGateway, err.Error())
			default:
				writeError(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		defer guest.Close()

		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return // Accept already replied with an HTTP error
		}
		defer ws.CloseNow()
		ws.SetReadLimit(2 << 20) // headers can be large (env values)

		client := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
		go func() {
			// Client → guest; on client EOF/disconnect, half-close toward
			// the guest so the agent sees it and kills the command.
			io.Copy(guest, client)
			if uc, ok := guest.(*net.UnixConn); ok {
				uc.CloseWrite()
			} else {
				guest.Close()
			}
		}()
		// Guest → client, through the handshake reader (it may hold
		// buffered bytes); ends when the agent closes after its exit frame.
		io.Copy(client, guestR)
		ws.Close(websocket.StatusNormalClosure, "")
	})

	mux.HandleFunc("DELETE /v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := m.Destroy(r.PathValue("id")); err != nil {
			switch {
			case errors.Is(err, manager.ErrNoSuchInstance):
				writeError(w, http.StatusNotFound, err.Error())
			case errors.Is(err, manager.ErrInstanceBusy):
				writeError(w, http.StatusConflict, err.Error())
			default:
				writeError(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		inst, ok := m.Get(r.PathValue("id"))
		if !ok {
			writeError(w, http.StatusNotFound, "no such instance")
			return
		}
		writeJSON(w, http.StatusOK, inst)
	})

	mux.HandleFunc("GET /v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, m.List(r.URL.Query().Get("environment")))
	})

	// Image blobs: the CLI content-addresses local kernel/rootfs files,
	// probes with HEAD, and uploads what the server is missing before
	// referencing the digest in a create request.
	mux.HandleFunc("HEAD /v1/images/{digest}", func(w http.ResponseWriter, r *http.Request) {
		if !m.HasImage(r.PathValue("digest")) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("PUT /v1/images/{digest}", func(w http.ResponseWriter, r *http.Request) {
		digest := r.PathValue("digest")
		if err := m.PutImage(digest, r.Body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		slog.Info("image blob stored", "digest", digest)
		w.WriteHeader(http.StatusCreated)
	})

	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apitypes.ErrorResponse{Error: msg})
}
