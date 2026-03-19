package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
)

type MCPServer struct {
	service *MailService
	logger  *log.Logger
}

func NewMCPServer(service *MailService, logger *log.Logger) *MCPServer {
	return &MCPServer{
		service: service,
		logger:  logger,
	}
}

func (s *MCPServer) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/mcp", s.handleMCP)
	return mux
}

func (s *MCPServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *MCPServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "only POST is supported", http.StatusMethodNotAllowed)
		return
	}

	var req JSONRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeRPCError(w, nil, -32700, fmt.Sprintf("parse request: %v", err))
		return
	}

	var (
		result any
		err    *JSONRPCError
	)

	switch req.Method {
	case "initialize":
		result = initializeResult()
	case "notifications/initialized":
		writeJSON(w, http.StatusNoContent, nil)
		return
	case "tools/list":
		result = toolsListResult()
	case "tools/call":
		result, err = s.handleToolCall(r, req.Params)
	default:
		err = &JSONRPCError{
			Code:    -32601,
			Message: fmt.Sprintf("method not found: %s", req.Method),
		}
	}

	if err != nil {
		s.writeRPCError(w, req.ID, err.Code, err.Message)
		return
	}

	writeJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  result,
	})
}

func (s *MCPServer) writeRPCError(w http.ResponseWriter, id any, code int, message string) {
	writeJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}
