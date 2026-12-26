package ipc

import (
	"encoding/json"
	"errors"
	"net"

	"github.com/rnixai/rnix/kernel"
)

// handleRecordStart starts execution recording for a process.
func (s *Server) handleRecordStart(conn net.Conn, rawPayload json.RawMessage) {
	var req RecordStartRequest
	if err := json.Unmarshal(rawPayload, &req); err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INVALID", Message: "invalid record_start request"}})
		return
	}

	pid, pidOK := s.resolvePID(req.PID, req.UUID)
	if !pidOK {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "NOT_FOUND", Message: "process not found"}})
		return
	}

	recordID, err := s.kern.StartRecording(pid)
	if err != nil {
		code := "INTERNAL"
		if sysErr, ok := errors.AsType[*kernel.SyscallError](err); ok {
			code = string(sysErr.Code)
		}
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: code, Message: err.Error()}})
		return
	}

	payload, _ := json.Marshal(RecordStartResponse{RecordID: recordID})
	writeResponse(conn, Response{OK: true, Payload: payload})
}

// handleRecordStop stops execution recording for a process.
func (s *Server) handleRecordStop(conn net.Conn, rawPayload json.RawMessage) {
	var req RecordStopRequest
	if err := json.Unmarshal(rawPayload, &req); err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INVALID", Message: "invalid record_stop request"}})
		return
	}

	pid, pidOK := s.resolvePID(req.PID, req.UUID)
	if !pidOK {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "NOT_FOUND", Message: "process not found"}})
		return
	}

	// Get event count before stopping
	var eventCount uint64
	if mgr := s.kern.GetRecordManager(); mgr != nil {
		eventCount = mgr.GetEventCount(pid)
	}

	if err := s.kern.StopRecording(pid); err != nil {
		code := "INTERNAL"
		if sysErr, ok := errors.AsType[*kernel.SyscallError](err); ok {
			code = string(sysErr.Code)
		}
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: code, Message: err.Error()}})
		return
	}

	payload, _ := json.Marshal(RecordStopResponse{EventCount: eventCount})
	writeResponse(conn, Response{OK: true, Payload: payload})
}

// handleRecordList lists all recorded sessions.
func (s *Server) handleRecordList(conn net.Conn) {
	mgr := s.kern.GetRecordManager()
	if mgr == nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INTERNAL", Message: "record manager not initialized"}})
		return
	}

	records, err := mgr.ListRecords()
	if err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INTERNAL", Message: err.Error()}})
		return
	}

	wireRecords := make([]RecordMetadataWire, len(records))
	for i, r := range records {
		wireRecords[i] = RecordMetadataWire{
			RecordID:   r.RecordID,
			PID:        r.PID,
			Intent:     r.Intent,
			StartTime:  r.StartTime.UnixMilli(),
			EventCount: r.EventCount,
			Status:     string(r.Status),
		}
		if !r.EndTime.IsZero() {
			wireRecords[i].EndTime = r.EndTime.UnixMilli()
		}
	}

	payload, _ := json.Marshal(RecordListResponse{Records: wireRecords})
	writeResponse(conn, Response{OK: true, Payload: payload})
}

// handleReplayLoad loads a recording and returns its metadata for replay.
func (s *Server) handleReplayLoad(conn net.Conn, rawPayload json.RawMessage) {
	var req ReplayLoadRequest
	if err := json.Unmarshal(rawPayload, &req); err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INVALID", Message: "invalid replay_load request"}})
		return
	}

	mgr := s.kern.GetRecordManager()
	if mgr == nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "INTERNAL", Message: "record manager not initialized"}})
		return
	}

	reader, err := mgr.LoadRecord(req.RecordID)
	if err != nil {
		writeResponse(conn, Response{OK: false, Error: &ErrorPayload{Code: "NOT_FOUND", Message: err.Error()}})
		return
	}

	meta := reader.Metadata()
	resp := ReplayLoadResponse{
		RecordID:    meta.RecordID,
		PID:         meta.PID,
		Intent:      meta.Intent,
		EventCount:  reader.EventCount(),
		StartTimeMs: meta.StartTime.UnixMilli(),
		Status:      string(meta.Status),
	}
	if !meta.EndTime.IsZero() {
		resp.EndTimeMs = meta.EndTime.UnixMilli()
	}

	payload, _ := json.Marshal(resp)
	writeResponse(conn, Response{OK: true, Payload: payload})
}
