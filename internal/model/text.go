package model

import "strings"

// Operation is the upstream call as people write it.
func (t ToolDef) Operation() string {
	if t.Protocol == ProtocolSOAP {
		return "SOAP " + t.Method
	}
	return t.Method + " " + t.Path
}

// Text names the read, or is empty when there is none.
func (s *SnapshotRef) Text() string {
	if s == nil {
		return ""
	}
	return s.ToolName
}

// Text describes the suggested way back, or is empty when there is none.
func (r *RollbackRef) Text() string {
	if r == nil {
		return ""
	}
	s := strings.TrimSpace(r.MethodOrOperation + " " + r.Path)
	if r.RestoreFromSnap {
		s += " with values from the snapshot"
	}
	if strings.HasPrefix(r.Notes, "TODO") {
		s += " (unverified guess)"
	}
	return s
}
