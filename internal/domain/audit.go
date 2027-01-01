package domain

import "time"

// AuditEntry is one row of the audit log: who did what to which resource,
// and when.
type AuditEntry struct {
	ID            string         `json:"id"`
	TenantID      string         `json:"tenant_id,omitempty"`
	ActorType     string         `json:"actor_type"` // api_key, user, system
	ActorID       string         `json:"actor_id"`
	ActorName     string         `json:"actor_name,omitempty"` // resolved from api_keys.name when ActorType=api_key
	Action        string         `json:"action"`
	ResourceType  string         `json:"resource_type"`
	ResourceID    string         `json:"resource_id"`
	ResourceLabel string         `json:"resource_label,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	IPAddress     string         `json:"ip_address,omitempty"`
	RequestID     string         `json:"request_id,omitempty"` // chi request UUID — joins back to server logs
	CreatedAt     time.Time      `json:"created_at"`
}

// Well-known audit actions.
const (
	AuditActionCreate   = "create"
	AuditActionUpdate   = "update"
	AuditActionDelete   = "delete"
	AuditActionCancel   = "cancel"
	AuditActionFinalize = "finalize"
	AuditActionVoid     = "void"
	AuditActionRevoke   = "revoke"
	AuditActionGrant    = "grant"
	// AuditActionCollect is an operator charging an invoice's saved card (POST
	// /v1/invoices/{id}/collect), and AuditActionSend an operator emailing an
	// invoice (POST /v1/invoices/{id}/send). These rows are the only record of
	// either (ADR-090).
	AuditActionCollect = "collect"
	AuditActionSend    = "send"
	// AuditActionRotate is a new value for an API key, a webhook secret or an
	// invoice's public link. It is not an update, so a query can show who
	// rotated what.
	AuditActionRotate = "rotate"
	// AuditActionRun is an operator starting a billing run (POST
	// /v1/billing/run). The rows of its invoices look the same whoever started
	// it, so only this one says who did. Do not change the word: stored rows
	// have it (ADR-090).
	AuditActionRun = "run"
	// AuditActionExport is an operator downloading a whole table as CSV
	// (/v1/exports/*.csv): customers, invoices, usage events or the audit log
	// itself. It is the one action that records a read, because a log that
	// does not show who copied it cannot be trusted.
	//
	// The row is written before the first byte is sent, and without it nothing
	// is sent (exportsHandler.auditExport, ADR-090). resource_type is the
	// table, and resource_id is empty.
	AuditActionExport = "export"
)
