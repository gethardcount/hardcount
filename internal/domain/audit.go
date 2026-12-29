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
	// AuditActionCollect covers an operator charging a finalized invoice's
	// saved card by hand (POST /invoices/{id}/collect). AuditActionSend
	// covers an operator sending an invoice email (POST /invoices/{id}/send).
	// Each writes an explicit audit row that names the money action it
	// performed. There is no catch-all audit middleware (ADR-090), so these
	// rows are the only record of either action.
	AuditActionCollect = "collect"
	AuditActionSend    = "send"
	// AuditActionRotate covers rotating a credential or token (API keys,
	// webhook secrets, hosted-invoice public tokens). It has its own action
	// so audit queries can show who rotated what, and when, apart from
	// ordinary updates.
	AuditActionRotate = "rotate"
	// AuditActionRun covers an operator starting a billing cycle
	// (POST /v1/billing/run). It has its own action because the per-invoice
	// finalize rows of a run are identical whether the scheduler or an
	// operator started the cycle. Only this row answers "who started it".
	// Its string is the one older rows for this route already carry, because
	// ADR-090 freezes the audit vocabulary.
	AuditActionRun = "run"
	// AuditActionExport covers bulk data egress: the /v1/exports/*.csv
	// streams that hand an operator a whole table in one request. They cover
	// customers and their PII, every invoice, a year of usage events, and the
	// audit log itself.
	//
	// It is the first action in this vocabulary that records a read. Every
	// other value marks a state change. A tamper-evidence system that cannot
	// show who copied the evidence has a hole in its chain of custody, and
	// Stripe and AWS CloudTrail both log data-export and read events. The
	// row is written before the first byte streams, and it fails closed
	// (exportsHandler.auditExport, ADR-090 §7).
	//
	// resource_type is the exported resource (customer, invoice, usage_event
	// or audit_log; subscription on rows of releases that had that export).
	// resource_id is empty, because a bulk export has no single subject.
	AuditActionExport = "export"
)
