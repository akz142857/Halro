package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type ProviderType string

const (
	ProviderOpenAI           ProviderType = "openai"
	ProviderAnthropic        ProviderType = "anthropic"
	ProviderAzureOpenAI      ProviderType = "azure_openai"
	ProviderDeepSeek         ProviderType = "deepseek"
	ProviderVolcengine       ProviderType = "volcengine"
	ProviderOpenAICompatible ProviderType = "openai_compatible"
	ProviderBedrock          ProviderType = "bedrock"
	ProviderGemini           ProviderType = "gemini"
	ProviderMiniMax          ProviderType = "minimax"
	ProviderKimi             ProviderType = "kimi"
	ProviderBigModel         ProviderType = "bigmodel"
)

type ProviderResourceKind string

const (
	ResourceFile ProviderResourceKind = "file"
	// ResourceInferenceCall is one synchronous generation or embedding the
	// caller gave an Idempotency-Key.
	//
	// It is the odd one here: every other kind exists because the caller asked
	// Halro to hold something, and this one holds nothing at all — no object
	// path, ever. What it records is that a key was used, what request it was
	// used for, and how far that request got, so a blind retry cannot become a
	// second billed call upstream. The answer is not kept, which is why a
	// repeat is refused rather than replayed.
	ResourceInferenceCall ProviderResourceKind = "inference_call"
	ResourceBatch         ProviderResourceKind = "batch"
	ResourceAsyncInvoke   ProviderResourceKind = "async_invoke"
	// ResourceDeferredResponse is one generation that was submitted on one
	// connection and collected on another. Unlike the three above it has no
	// upstream twin at all (ADR 0021): the upstream sees an ordinary
	// synchronous call and never learns Halro answered it later.
	ResourceDeferredResponse ProviderResourceKind = "deferred_response"
)

// The statuses a deferred response moves through. Everything outside the
// terminal three is work Halro still owes the caller.
const (
	DeferredQueued     = "queued"
	DeferredInProgress = "in_progress"
	DeferredCompleted  = "completed"
	DeferredFailed     = "failed"
	DeferredCancelled  = "cancelled"
)

// DeferredTerminal reports whether a deferred response has an answer to give.
func DeferredTerminal(status string) bool {
	switch status {
	case DeferredCompleted, DeferredFailed, DeferredCancelled:
		return true
	}
	return false
}

type ProviderResource struct {
	ID           string               `json:"id"`
	Kind         ProviderResourceKind `json:"kind"`
	ProjectID    string               `json:"project_id"`
	ProviderID   string               `json:"provider_id"`
	DeploymentID string               `json:"deployment_id"`
	PublicModel  string               `json:"public_model"`
	ProfileID    ProviderProfileID    `json:"profile_id"`
	Region       string               `json:"region"`
	UpstreamID   string               `json:"upstream_id"`
	// KeyID names the Gateway Key that submitted the work. A deferred response
	// runs on a connection the key never touched, so the identifier is how the
	// worker asks whether that key is still one this instance accepts. The key
	// itself is never stored: keeping a Gateway Key to replay it later would be
	// worse than anything replaying it enables.
	KeyID              string   `json:"key_id,omitempty"`
	WorkUnitID         string   `json:"work_unit_id,omitempty"`
	RunID              string   `json:"run_id,omitempty"`
	IdempotencyKeyHash [32]byte `json:"idempotency_key_hash"`
	RequestFingerprint [32]byte `json:"request_fingerprint"`
	CreationStatus     string   `json:"creation_status"`
	// ReservedBy names the process that wrote the reservation. A reservation
	// still held by a process that is gone can never complete on its own, and
	// the data directory is exclusive, so a value other than the running
	// instance's means the request that made it died.
	ReservedBy        string `json:"reserved_by,omitempty"`
	CleanupStatus     string `json:"cleanup_status,omitempty"`
	Status            string `json:"status"`
	ObjectPath        string `json:"object_path,omitempty"`
	ObjectContentType string `json:"object_content_type,omitempty"`
	// ObjectFilename and ObjectPurpose are what the upstream would have been
	// asked for. A resource with no upstream twin has no one to ask, so the
	// record carries them: it is the whole truth about that object rather than a
	// pointer to somewhere the truth lives.
	ObjectFilename string `json:"object_filename,omitempty"`
	ObjectPurpose  string `json:"object_purpose,omitempty"`
	// ObjectBytes is the plaintext size of the object or its upload reservation.
	// The sealed file on disk is larger than the uploaded bytes.
	ObjectBytes int64 `json:"object_bytes,omitempty"`
	// InputFileID, OutputFileID and ErrorFileID are the Halro identifiers of the
	// files a batch refers to, recorded so the batch can name them without
	// echoing the upstream's own identifiers back to the caller. A batch that
	// has not produced results yet leaves the last two empty, and a record
	// written before these fields existed leaves all three empty — which reads
	// as "not known here" rather than as a wrong answer.
	//
	// They live on the record rather than being derived on demand because
	// registering the result files is a write, and a batch is polled: without
	// somewhere to remember the answer, every poll would mint a new identifier
	// for the same upstream file.
	InputFileID  string `json:"input_file_id,omitempty"`
	OutputFileID string `json:"output_file_id,omitempty"`
	ErrorFileID  string `json:"error_file_id,omitempty"`
	// InputObjectPath is the sealed request a deferred response has not made
	// yet. It exists only while the upstream still has to be asked: once the
	// answer is in hand, keeping the caller's prompt would be storing a copy of
	// their traffic for no remaining purpose, so it is erased.
	InputObjectPath string `json:"input_object_path,omitempty"`
	// SubmittedAt, StartedAt and CompletedAt are the deferred state machine's
	// timestamps, distinct from CreatedAt/UpdatedAt because Retry-After is
	// computed from how long the caller has actually been waiting.
	SubmittedAt time.Time `json:"submitted_at,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
	// RetrievedAt starts the cool-off window. A terminal answer is not reaped
	// the instant it is served, because an HTTP 200 leaving Halro is not proof
	// the caller received it.
	RetrievedAt time.Time `json:"retrieved_at,omitempty"`
	// AttemptID is the request identifier the ledger recorded for this record's
	// execution, so an audit or a usage question can be answered in both
	// directions. It is written on failure as well as success: a failed deferred
	// request is exactly the one an operator has to be able to look up.
	AttemptID string `json:"attempt_id,omitempty"`
	// ErrorCode and ErrorMessage explain a terminal failure. Neither ever
	// carries material the caller wrote or the model produced.
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	Revision     uint64    `json:"revision"`
}

func (r *ProviderResource) GetRevision() uint64  { return r.Revision }
func (r *ProviderResource) SetRevision(v uint64) { r.Revision = v }
func (r ProviderResource) Validate() error {
	var problems []error
	if r.ID == "" || r.ProjectID == "" || r.ProviderID == "" || r.DeploymentID == "" || r.ProfileID == "" || r.PublicModel == "" {
		problems = append(problems, errors.New("resource identity and owner are required"))
	}
	switch r.Kind {
	case ResourceFile, ResourceBatch, ResourceAsyncInvoke, ResourceDeferredResponse, ResourceInferenceCall:
	default:
		problems = append(problems, errors.New("resource kind is invalid"))
	}
	if r.Kind == ResourceInferenceCall && (r.ObjectPath != "" || r.InputObjectPath != "") {
		// The whole point of the kind is that it stores no caller content. A
		// record that acquired an object would be a third place bodies live,
		// added by accident rather than by decision.
		problems = append(problems, errors.New("an inference call record cannot carry an object"))
	}
	if r.Kind == ResourceDeferredResponse {
		switch r.Status {
		case DeferredQueued, DeferredInProgress, DeferredCompleted, DeferredFailed, DeferredCancelled:
		default:
			problems = append(problems, errors.New("deferred response status is invalid"))
		}
		if r.SubmittedAt.IsZero() {
			problems = append(problems, errors.New("deferred response submission time is required"))
		}
	}
	if (r.WorkUnitID == "") != (r.RunID == "") {
		problems = append(problems, errors.New("resource Run attribution requires both ids"))
	} else if r.RunID != "" && (!ValidWorkUnitID(r.WorkUnitID) || !ValidRunID(r.RunID)) {
		problems = append(problems, errors.New("resource Run attribution is invalid"))
	}
	if r.CreationStatus == "" || r.Status == "" || r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() || r.ExpiresAt.IsZero() || !r.ExpiresAt.After(r.CreatedAt) {
		problems = append(problems, errors.New("resource lifecycle is invalid"))
	}
	if r.CleanupStatus != "" && r.CleanupStatus != "deleting" && r.CleanupStatus != "pending" {
		problems = append(problems, errors.New("resource cleanup status is invalid"))
	}
	return errors.Join(problems...)
}

// ExpiryReapable prevents TTL maintenance from discarding the only owner
// mapping for an operation that may still be running upstream.
func (r ProviderResource) ExpiryReapable() bool {
	if r.Kind == ResourceInferenceCall {
		// The one kind with nothing upstream to strand: no object, no upstream
		// identifier, nobody who can come back for it. The record exists only
		// to refuse a retry while the key is live, so once the key has expired
		// there is nothing left for keeping it to protect — and the records a
		// caller most needs released are exactly the ones every other kind
		// withholds here, because a failed or interrupted call is what a retry
		// follows.
		return true
	}
	if r.CreationStatus != "completed" {
		return r.UnusedFileReservation()
	}
	if r.Kind == ResourceFile {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(r.Status)) {
	case "completed", "failed", "expired", "cancelled", "canceled", "succeeded":
		return true
	default:
		return false
	}
}

type Credential struct {
	ID            string           `json:"id"`
	Name          string           `json:"name"`
	Type          ProviderType     `json:"type"`
	AccessSurface AccessSurface    `json:"access_surface"`
	Scheme        CredentialScheme `json:"scheme"`
	Audience      string           `json:"audience"`
	Ciphertext    []byte           `json:"ciphertext"`
	KeyVersion    uint16           `json:"key_version"`
	// UsagePolicyAcknowledgement is absent on unrestricted products and on
	// legacy restricted records. Absence on a restricted product is not a
	// migration default: activation withholds it until an operator explicitly
	// accepts the current revision.
	UsagePolicyAcknowledgement *UsagePolicyAcknowledgement `json:"usage_policy_acknowledgement,omitempty"`
	// ExpiresAt is the operator's record of when the upstream stops honouring
	// this secret — a Bedrock API key's lifetime, an STS session, a provider
	// key with a rotation policy. Optional, because most secrets have no
	// declared end, and advisory: the gateway does not refuse traffic on it,
	// because it is a typed-in date rather than anything the upstream told us.
	// What it buys is the rotation being planned instead of discovered from a
	// 401 in production.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	Revision  uint64     `json:"revision"`
}

const (
	ProviderEgressProxyKindHTTPConnect = "http_connect"
	ProviderEgressCredentialType       = ProviderType("provider_egress_proxy")
	MaxProviderEgressProxies           = 32
)

// ProviderEgressProxy is an administrator-managed, explicitly selected
// network path for Provider traffic. Authentication material lives in an
// internal Vault credential; only its reference is stored here.
type ProviderEgressProxy struct {
	ID                      string     `json:"id"`
	Name                    string     `json:"name"`
	Kind                    string     `json:"kind"`
	Endpoint                string     `json:"endpoint"`
	AllowPrivateEndpoint    bool       `json:"allow_private_endpoint"`
	AllowLoopbackEndpoint   bool       `json:"allow_loopback_endpoint"`
	BasicAuthCredentialID   string     `json:"basic_auth_credential_id,omitempty"`
	AllowCleartextBasicAuth bool       `json:"allow_cleartext_basic_auth"`
	CreatedAt               time.Time  `json:"created_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
	DeletedAt               *time.Time `json:"deleted_at,omitempty"`
	Revision                uint64     `json:"revision"`
}

func (p *ProviderEgressProxy) GetRevision() uint64      { return p.Revision }
func (p *ProviderEgressProxy) SetRevision(value uint64) { p.Revision = value }

func (p ProviderEgressProxy) Validate() error {
	var problems []error
	// An empty value is meaningful only on ProviderInstance, where it selects
	// direct egress. A proxy resource itself must always have an identity.
	if p.ID == "" || !validEgressProxyID(p.ID) {
		problems = append(problems, errors.New("Provider egress proxy id is invalid"))
	}
	if strings.TrimSpace(p.Name) == "" || len(p.Name) > 128 {
		problems = append(problems, errors.New("Provider egress proxy name must contain 1 to 128 bytes"))
	}
	if p.Kind != ProviderEgressProxyKindHTTPConnect {
		problems = append(problems, errors.New("Provider egress proxy kind must be http_connect"))
	}
	endpoint, err := url.Parse(p.Endpoint)
	if err != nil || endpoint.Scheme == "" || endpoint.Hostname() == "" {
		problems = append(problems, errors.New("Provider egress proxy endpoint must be an absolute HTTP or HTTPS URL"))
		return errors.Join(problems...)
	}
	if endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		problems = append(problems, errors.New("Provider egress proxy endpoint scheme must be http or https"))
	}
	if endpoint.User != nil {
		problems = append(problems, errors.New("Provider egress proxy endpoint userinfo is not allowed"))
	}
	if endpoint.Path != "" || endpoint.RawPath != "" || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		problems = append(problems, errors.New("Provider egress proxy endpoint path, query, and fragment are not allowed"))
	}
	port, portErr := strconv.Atoi(endpoint.Port())
	if endpoint.Port() == "" || portErr != nil || port < 1 || port > 65535 {
		problems = append(problems, errors.New("Provider egress proxy endpoint requires a numeric port"))
	}
	if strings.Contains(endpoint.Hostname(), "%") {
		problems = append(problems, errors.New("Provider egress proxy endpoint IPv6 zone identifiers are not allowed"))
	}
	if p.BasicAuthCredentialID != "" && endpoint.Scheme == "http" && !p.AllowCleartextBasicAuth {
		problems = append(problems, errors.New("allow_cleartext_basic_auth must be true to send Basic auth over HTTP"))
	}
	if p.BasicAuthCredentialID == "" && p.AllowCleartextBasicAuth {
		problems = append(problems, errors.New("allow_cleartext_basic_auth requires configured Basic auth"))
	}
	if endpoint.Scheme != "http" && p.AllowCleartextBasicAuth {
		problems = append(problems, errors.New("allow_cleartext_basic_auth is only valid for an HTTP endpoint"))
	}
	return errors.Join(problems...)
}

func (c *Credential) GetRevision() uint64      { return c.Revision }
func (c *Credential) SetRevision(value uint64) { c.Revision = value }

func (c Credential) Validate() error {
	var problems []error
	if c.ID == "" {
		problems = append(problems, errors.New("credential id is required"))
	}
	if strings.TrimSpace(c.Name) == "" {
		problems = append(problems, errors.New("credential name is required"))
	}
	if c.Type == "" {
		problems = append(problems, errors.New("credential type is required"))
	}
	_, knownType := DefaultProviderProfile(c.Type)
	resolved, compatible := ResolveCredentialProfile(c.Type, c.AccessSurface, c.Scheme)
	compatible = compatible && c.AccessSurface == resolved.AccessSurface && c.Scheme == resolved.CredentialScheme
	if knownType && !compatible {
		problems = append(problems, errors.New("credential access surface or scheme is incompatible"))
	} else if !knownType && (c.AccessSurface != "" || c.Scheme != "") {
		problems = append(problems, errors.New("custom credential types cannot declare a provider access surface or scheme"))
	}
	if strings.TrimSpace(c.Audience) == "" {
		problems = append(problems, errors.New("credential audience is required"))
	}
	if len(c.Ciphertext) == 0 {
		problems = append(problems, errors.New("credential ciphertext is required"))
	}
	if c.UsagePolicyAcknowledgement != nil {
		if err := c.UsagePolicyAcknowledgement.ValidateForSurface(c.AccessSurface); err != nil {
			problems = append(problems, err)
		}
	}
	// A zero timestamp is what an unparsed or half-built value decays to, and
	// stored as "expires" it would read as the year 1. No expiry is nil.
	if c.ExpiresAt != nil && c.ExpiresAt.IsZero() {
		problems = append(problems, errors.New("credential expiry must be a real instant or absent"))
	}
	return errors.Join(problems...)
}

type Project struct {
	ID                   string        `json:"id"`
	Name                 string        `json:"name"`
	Enabled              bool          `json:"enabled"`
	AllowedModels        []string      `json:"allowed_models"`
	RPM                  int64         `json:"rpm"`
	TPM                  int64         `json:"tpm"`
	MaxConcurrency       int64         `json:"max_concurrency"`
	DailyBudgetMicrosUSD int64         `json:"daily_budget_micros_usd"`
	MaxInputTokens       int64         `json:"max_input_tokens"`
	MaxOutputTokens      int64         `json:"max_output_tokens"`
	MaxRequestBytes      int64         `json:"max_request_bytes"`
	MaxStreamDuration    time.Duration `json:"max_stream_duration"`
	// DeferredResponses turns on `background: true` for this Project. It is off
	// unless an operator says otherwise, because turning it on changes what the
	// instance's data directory holds: the output of successful requests starts
	// being written to disk, where until now only captured failures were.
	DeferredResponses bool `json:"deferred_responses"`
	// MaxDeferredQueue bounds how many submissions may be waiting at once. Zero
	// means the instance default. An unbounded queue is fail-open exactly when
	// it matters — an upstream slows down, the queue grows silently, and every
	// entry is a promise of an answer.
	MaxDeferredQueue   int64               `json:"max_deferred_queue"`
	AllowedCIDRs       []netip.Prefix      `json:"allowed_cidrs"`
	RedactionPolicyID  string              `json:"redaction_policy_id"`
	TokenGuardPolicyID string              `json:"token_guard_policy_id"`
	RunGovernance      RunGovernanceConfig `json:"run_governance"`
	CreatedAt          time.Time           `json:"created_at"`
	UpdatedAt          time.Time           `json:"updated_at"`
	Revision           uint64              `json:"revision"`
	DeletedAt          *time.Time          `json:"deleted_at,omitempty"`
}

func (p *Project) GetRevision() uint64      { return p.Revision }
func (p *Project) SetRevision(value uint64) { p.Revision = value }

// MaxProjectNameLength bounds the stored name so every caller — console, script, or
// future front end — hits the same limit. The web form mirrors this value.
const MaxProjectNameLength = 128

// MaxProjectAllowedModels bounds the alias list. Every Gateway request scans it
// to decide whether the alias is permitted, so an unbounded list is work on the
// hot path that an Admin write can grow without limit. It is far above any real
// topology: an instance with more aliases than this has more public models than
// the console can meaningfully present.
const MaxProjectAllowedModels = 256

// MaxDeferredQueueCeiling bounds what an operator may set a Project's deferred
// queue to. Every queued submission holds a sealed copy of the caller's request
// on disk and a record in bbolt until it runs, so the ceiling is what stops an
// Admin write from turning a slow upstream into an unbounded local store.
const MaxDeferredQueueCeiling = 10_000

// DefaultMaxDeferredQueue is the depth a Project gets when it names none. It is
// deliberately small: a queue this size already absorbs a minute of a busy
// Project's submissions, and a caller told 429 immediately learns more than one
// whose request waits an hour.
const DefaultMaxDeferredQueue = 100

var ErrDeferredDuplicate = errors.New("deferred response key already exists")
var ErrDeferredQueueFull = errors.New("the deferred response queue is full")

func DeferredQueueLimit(configured int64) int64 {
	if configured <= 0 {
		return DefaultMaxDeferredQueue
	}
	return configured
}

func (p Project) Validate() error {
	var problems []error
	if p.ID == "" {
		problems = append(problems, errors.New("project id is required"))
	}
	if name := strings.TrimSpace(p.Name); name == "" {
		problems = append(problems, errors.New("project name is required"))
	} else if len([]rune(name)) > MaxProjectNameLength {
		problems = append(problems, errors.New("project name is too long"))
	}
	// The alias list is a durable field like any other, so its rules belong
	// here rather than only in the Admin handler that happens to write it.
	// Cross-referencing an alias against the routes that provide it stays in
	// the handler — that needs the store — but shape does not.
	if len(p.AllowedModels) > MaxProjectAllowedModels {
		problems = append(problems, errors.New("allowed_models has too many entries"))
	}
	seenAlias := make(map[string]struct{}, len(p.AllowedModels))
	for _, alias := range p.AllowedModels {
		if strings.TrimSpace(alias) == "" {
			problems = append(problems, errors.New("allowed_models must not contain an empty alias"))
			continue
		}
		if alias != strings.TrimSpace(alias) {
			problems = append(problems, errors.New("allowed_models alias must not be padded with whitespace: "+alias))
			continue
		}
		if _, repeated := seenAlias[alias]; repeated {
			// A repeat is not merely redundant: it is a second answer to "which
			// aliases may this project call" that no reader reconciles, and it
			// silently doubles the scan every request pays.
			problems = append(problems, errors.New("allowed_models repeats alias "+alias))
			continue
		}
		seenAlias[alias] = struct{}{}
	}
	for name, value := range map[string]int64{
		"rpm":                     p.RPM,
		"tpm":                     p.TPM,
		"max_concurrency":         p.MaxConcurrency,
		"daily_budget_micros_usd": p.DailyBudgetMicrosUSD,
		"max_input_tokens":        p.MaxInputTokens,
		"max_output_tokens":       p.MaxOutputTokens,
		"max_request_bytes":       p.MaxRequestBytes,
		"max_deferred_queue":      p.MaxDeferredQueue,
	} {
		if value < 0 {
			problems = append(problems, errors.New(name+" cannot be negative"))
		}
	}
	if p.MaxDeferredQueue > MaxDeferredQueueCeiling {
		problems = append(problems, errors.New("max_deferred_queue is above the ceiling"))
	}
	if err := p.RunGovernance.Validate(); err != nil {
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// GatewayKey is a persistence model, not a response model: the metadata store encodes it
// with encoding/json, so KeyHash cannot be tagged json:"-" without dropping the hash on
// write. Admin handlers must serialise gatewayKeyView instead of this struct — the
// TestAdminKeyResponsesNeverExposeKeyHash regression test enforces that.
type GatewayKey struct {
	ID          string         `json:"id"`
	ProjectID   string         `json:"project_id"`
	Name        string         `json:"name"`
	HashVersion uint16         `json:"hash_version"`
	KeyHash     [32]byte       `json:"key_hash"`
	Enabled     bool           `json:"enabled"`
	Scopes      []GatewayScope `json:"scopes"`
	ExpiresAt   *time.Time     `json:"expires_at,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	Revision    uint64         `json:"revision"`
	DeletedAt   *time.Time     `json:"deleted_at,omitempty"`
}

// There is deliberately no LastUsedAt here. One existed, was serialised through
// the Admin API and rendered in the console, and was never written by anything —
// so every key read as "never used", and an incident procedure that told an
// operator to correlate a leak against it was pointing at a field that is always
// absent. It is removed rather than implemented because recording it means a
// bbolt write on the Gateway request path for a value nothing enforces; what an
// incident actually needs is which key spent what, and the audit trail and Usage
// data already answer that. If it ever comes back it must arrive with its write.

type ProviderInstance struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	Type             ProviderType      `json:"type"`
	BaseURL          string            `json:"base_url"`
	APIVersion       string            `json:"api_version,omitempty"`
	CredentialID     string            `json:"credential_id"`
	AccessSurface    AccessSurface     `json:"access_surface"`
	ProfileID        ProviderProfileID `json:"profile_id"`
	CredentialScheme CredentialScheme  `json:"credential_scheme"`
	// A connection is admitted separately from its credential because choosing
	// the live profile is itself a product-boundary decision. Both proofs are
	// checked whenever topology is activated.
	UsagePolicyAcknowledgement *UsagePolicyAcknowledgement `json:"usage_policy_acknowledgement,omitempty"`
	// BedrockProjectID selects the Bedrock Project (Workspace, in the Anthropic
	// protocol's naming — AWS documents them as one resource) that requests
	// through this provider are associated with. Empty means the account's
	// default project, which is also what every record written before this
	// field existed means: no header is sent, and AWS associates the request
	// with the default. That is why adding it needs no migration.
	//
	// Provider-level rather than binding-level because a binding is uniquely
	// keyed by (provider, profile) and cannot repeat, so it cannot carry a
	// dimension an operator needs several of. Two projects are two providers,
	// which may share one credential.
	BedrockProjectID string `json:"bedrock_project_id,omitempty"`
	// EgressProxyID selects one operator-approved, Admin-managed CONNECT
	// connector. Empty selects the direct path. The value is
	// stored on the Provider connection so every profile binding shares one
	// network trust boundary.
	EgressProxyID string `json:"egress_proxy_id,omitempty"`
	// AllowedAnthropicBetas names the anthropic-beta tokens this connection may
	// forward. Empty means none, which is also what every record written before
	// this field existed means — no header is sent — so adding it needs no
	// migration.
	//
	// It is an allowlist rather than a boolean because a beta token is a request
	// for behaviour Halro has not modelled: some are inert additions, others move
	// work upstream (code execution, MCP egress) or change what a response means.
	// The operator names the ones they have accepted, per connection, rather than
	// opening the whole beta surface at once.
	AllowedAnthropicBetas  []string                 `json:"allowed_anthropic_betas,omitempty"`
	AllowedHosts           []string                 `json:"allowed_hosts"`
	Capabilities           ProviderCapabilities     `json:"capabilities"`
	CapabilityEvidence     CapabilityEvidenceSet    `json:"capability_evidence"`
	Bindings               []ProviderProfileBinding `json:"bindings,omitempty"`
	MaxConcurrency         int64                    `json:"max_concurrency"`
	Enabled                bool                     `json:"enabled"`
	LastTestStatus         DeploymentTestStatus     `json:"last_test_status,omitempty"`
	LastTestedAt           *time.Time               `json:"last_tested_at,omitempty"`
	LastTestLatencyMillis  int64                    `json:"last_test_latency_millis,omitempty"`
	LastTestErrorClass     string                   `json:"last_test_error_class,omitempty"`
	LastTestRevision       uint64                   `json:"last_test_revision,omitempty"`
	LastTestRuntimeID      string                   `json:"last_test_runtime_id,omitempty"`
	LastTestEgressMode     string                   `json:"last_test_egress_mode,omitempty"`
	LastTestProxyStage     string                   `json:"last_test_proxy_stage,omitempty"`
	LastTestProxyStatus    int                      `json:"last_test_proxy_status,omitempty"`
	LastTestHealthyTargets int                      `json:"last_test_healthy_targets,omitempty"`
	LastTestTotalTargets   int                      `json:"last_test_total_targets,omitempty"`
	CreatedAt              time.Time                `json:"created_at"`
	UpdatedAt              time.Time                `json:"updated_at"`
	Revision               uint64                   `json:"revision"`
	DeletedAt              *time.Time               `json:"deleted_at,omitempty"`
}

// ProviderProfileBinding binds one immutable provider protocol profile to a
// connection. The provider's legacy profile fields remain a projection of the
// first binding while v1 clients are supported.
type ProviderProfileBinding struct {
	ID                 string                `json:"id"`
	ProviderID         string                `json:"provider_id"`
	ProfileID          ProviderProfileID     `json:"profile_id"`
	AccessSurface      AccessSurface         `json:"access_surface"`
	CredentialScheme   CredentialScheme      `json:"credential_scheme"`
	Capabilities       ProviderCapabilities  `json:"capabilities"`
	CapabilityEvidence CapabilityEvidenceSet `json:"capability_evidence"`
	Enabled            bool                  `json:"enabled"`
}

func DefaultProviderProfileBindingID(providerID string, profileID ProviderProfileID) string {
	return providerID + ":" + string(profileID)
}

// retired says the record being validated is a tombstone. A deleted provider is
// read by nothing that acts on capabilities, and refusing its write would leave
// a record that predates the ceiling permanently undeletable — the operator
// cannot lower a capability set on a provider they are removing.
func (b ProviderProfileBinding) Validate(providerID string, providerType ProviderType, retired bool) error {
	if strings.TrimSpace(b.ID) == "" {
		return errors.New("provider profile binding id is required")
	}
	if b.ProviderID != providerID {
		return errors.New("provider profile binding provider id is incompatible")
	}
	if err := ValidateProviderProfile(providerType, b.AccessSurface, b.ProfileID, b.CredentialScheme); err != nil {
		return err
	}
	if b.Enabled && !b.Capabilities.AnyOperation() {
		return errors.New("provider profile binding must declare at least one operation capability")
	}
	if b.Capabilities.Streaming && !b.Capabilities.Chat {
		return errors.New("streaming capability requires chat capability")
	}
	// The ceiling belongs here rather than only in the Admin handler. Validate is
	// what PutProvider calls, so this is the boundary every write crosses —
	// Admin API, restore, or a future caller that does not exist yet. A profile
	// whose capabilities the build fixes must never be widened by a stored
	// record, because everything downstream (capability detection plans, the
	// data-plane preflight) reads the binding and believes it.
	//
	// Every profile is bounded here, not only the immutable ones. Bounding those
	// alone left the bindings array as a way in: the provider-level ceiling runs
	// against the capabilities field, and PutProvider then replaces that field
	// with the summary of these bindings, so whatever a binding declared became
	// the connection's capabilities without ever meeting a ceiling.
	if !retired && !ProviderCapabilitiesSubset(b.Capabilities, MaxProviderCapabilitiesForProfile(providerType, b.ProfileID)) {
		if IsImmutableCapabilityProfile(b.ProfileID) {
			return errors.New("provider profile binding capabilities exceed the immutable operation profile")
		}
		return errors.New("provider profile binding capabilities exceed what this profile can serve")
	}
	if err := b.CapabilityEvidence.Validate(b.Capabilities); err != nil {
		return err
	}
	return nil
}

func (p ProviderInstance) EffectiveProfileBindings() []ProviderProfileBinding {
	if len(p.Bindings) != 0 {
		result := make([]ProviderProfileBinding, len(p.Bindings))
		copy(result, p.Bindings)
		return result
	}
	return []ProviderProfileBinding{{
		ID: DefaultProviderProfileBindingID(p.ID, p.ProfileID), ProviderID: p.ID, ProfileID: p.ProfileID,
		AccessSurface: p.AccessSurface, CredentialScheme: p.CredentialScheme,
		Capabilities: p.Capabilities, CapabilityEvidence: p.CapabilityEvidence.Clone(), Enabled: p.Enabled,
	}}
}

func (p ProviderInstance) ProfileBinding(id string) (ProviderProfileBinding, bool) {
	for _, binding := range p.EffectiveProfileBindings() {
		if binding.ID == id {
			return binding, true
		}
	}
	return ProviderProfileBinding{}, false
}

func BindingsCapabilitiesSummary(bindings []ProviderProfileBinding) (ProviderCapabilities, CapabilityEvidenceSet) {
	var summary ProviderCapabilities
	evidence := EvidenceForCapabilities(summary, EvidenceDeclared)
	for _, binding := range bindings {
		if !binding.Enabled {
			continue
		}
		c := binding.Capabilities
		for _, field := range capabilityFields {
			if *field.Value(&c) {
				*field.Value(&summary) = true
			}
		}
		if c.MaxContextTokens > summary.MaxContextTokens {
			summary.MaxContextTokens = c.MaxContextTokens
		}
		if c.MaxOutputTokens > summary.MaxOutputTokens {
			summary.MaxOutputTokens = c.MaxOutputTokens
		}
		for name, value := range binding.CapabilityEvidence {
			if evidenceRank(value) > evidenceRank(evidence[name]) {
				evidence[name] = value
			}
		}
	}
	evidence = NormalizeCapabilityEvidence(summary, evidence, EvidenceDeclared)
	return summary, evidence
}

type ProviderCapabilities struct {
	Chat           bool `json:"chat"`
	Streaming      bool `json:"streaming"`
	Embeddings     bool `json:"embeddings"`
	Moderations    bool `json:"moderations"`
	Images         bool `json:"images"`
	Transcriptions bool `json:"transcriptions"`
	Speech         bool `json:"speech"`
	Files          bool `json:"files"`
	Batches        bool `json:"batches"`
	Rerank         bool `json:"rerank"`
	AsyncGenerate  bool `json:"async_generate"`
	Tools          bool `json:"tools"`
	Vision         bool `json:"vision"`
	// FetchedImage is the half of vision that says where the picture comes from.
	// Vision means the target can read an image; this means it will go and get
	// one the request only names. They are not the same claim and no provider
	// treats them as one: Bedrock reads bytes a request carries and fetches
	// nothing, while OpenAI, Anthropic and DeepSeek do both.
	//
	// It was a per-profile request-field declaration before, which put half of
	// one fact in a layer the console never showed. A capability an operator can
	// see, tick and be refused on by the same rule is the whole point of the
	// distinction existing at all — and it is spelled once here rather than three
	// times, once per northbound endpoint's name for the same member.
	FetchedImage bool `json:"fetched_image"`
	// JSONObject and StructuredOutputs are the two halves of what used to be one
	// json_mode switch, and no provider serves them as one thing. JSONObject is
	// the schema-less mode that only promises the answer parses as JSON;
	// StructuredOutputs is a schema the upstream enforces — OpenAI's json_schema,
	// Anthropic's output_config.format.
	//
	// One switch could not describe any of the three providers honestly.
	// Anthropic has the schema and no schema-less mode at all, DeepSeek has the
	// schema-less mode and no schema, and on OpenAI the split is per model rather
	// than per connection. A deployment that declared json_mode on the strength
	// of the half it has was routed the other half and refused upstream, after
	// the budget reservation, naming a field its operator never chose.
	JSONObject        bool `json:"json_object"`
	StructuredOutputs bool `json:"structured_outputs"`
	DeveloperRole     bool `json:"developer_role"`
	Reasoning         bool `json:"reasoning"`
	StreamUsage       bool `json:"stream_usage"`
	// ProviderExecutedTools admits tools the upstream runs itself — web_search,
	// web_fetch, code_execution. Enabling it means accepting that this connection
	// originates network calls Halro never sees and SafeTransport never filters,
	// so it is off by default on every profile and has to be turned on per
	// connection by whoever owns that egress.
	ProviderExecutedTools bool  `json:"provider_executed_tools"`
	MaxContextTokens      int64 `json:"max_context_tokens"`
	MaxOutputTokens       int64 `json:"max_output_tokens"`
}

func (p *ProviderInstance) GetRevision() uint64      { return p.Revision }
func (p *ProviderInstance) SetRevision(value uint64) { p.Revision = value }

func (p ProviderInstance) Validate() error {
	var problems []error
	if p.ID == "" {
		problems = append(problems, errors.New("provider id is required"))
	}
	if strings.TrimSpace(p.Name) == "" {
		problems = append(problems, errors.New("provider name is required"))
	}
	switch p.Type {
	case ProviderOpenAI, ProviderAnthropic, ProviderAzureOpenAI, ProviderDeepSeek, ProviderVolcengine, ProviderOpenAICompatible, ProviderGemini, ProviderBedrock, ProviderMiniMax, ProviderKimi, ProviderBigModel:
	default:
		problems = append(problems, errors.New("provider type is not implemented"))
	}
	if p.Type == ProviderAzureOpenAI && strings.TrimSpace(p.APIVersion) == "" {
		problems = append(problems, errors.New("azure openai api version is required"))
	}
	if err := ValidateProviderProfile(p.Type, p.AccessSurface, p.ProfileID, p.CredentialScheme); err != nil {
		problems = append(problems, err)
	}
	if strings.TrimSpace(p.BaseURL) == "" {
		problems = append(problems, errors.New("provider base URL is required"))
	}
	if p.CredentialID == "" {
		problems = append(problems, errors.New("provider credential id is required"))
	}
	if !validEgressProxyID(p.EgressProxyID) {
		problems = append(problems, errors.New("provider egress proxy id is invalid"))
	}
	if p.UsagePolicyAcknowledgement != nil {
		if err := p.UsagePolicyAcknowledgement.ValidateForSurface(p.AccessSurface); err != nil {
			problems = append(problems, err)
		}
	}
	if p.BedrockProjectID != "" && p.AccessSurface != SurfaceBedrockMantle {
		// Every other surface has no such concept, so a value here would be
		// stored and never sent — a setting that silently does nothing.
		problems = append(problems, errors.New("bedrock project id is only valid on the Bedrock Mantle access surface"))
	}
	if err := ValidateBedrockProjectID(p.BedrockProjectID); err != nil {
		problems = append(problems, err)
	}
	if err := ValidateAnthropicBetaTokens(p.AllowedAnthropicBetas); err != nil {
		problems = append(problems, err)
	}
	if len(p.AllowedAnthropicBetas) > 0 && !ProfileSendsAnthropicBetas(p.ProfileID) {
		// The header is only ever sent on the native Anthropic Messages path, which
		// is a property of the profile, not of the surface: Bedrock Mantle also
		// carries OpenAI chat and responses profiles, and a token stored on one of
		// those would never be sent — exactly the setting-that-does-nothing this
		// check exists to prevent.
		problems = append(problems, errors.New("anthropic beta tokens are only valid on an Anthropic Messages provider profile"))
	}
	if len(p.AllowedHosts) == 0 {
		problems = append(problems, errors.New("provider allowed hosts must not be empty"))
	}
	capabilities := p.Capabilities
	if !capabilities.AnyOperation() && (p.Enabled || len(p.Bindings) == 0) {
		problems = append(problems, errors.New("provider must declare at least one operation capability"))
	}
	if capabilities.Streaming && !capabilities.Chat {
		problems = append(problems, errors.New("streaming capability requires chat capability"))
	}
	if capabilities.MaxContextTokens < 0 || capabilities.MaxOutputTokens < 0 ||
		(capabilities.MaxContextTokens > 0 && capabilities.MaxOutputTokens > capabilities.MaxContextTokens) {
		problems = append(problems, errors.New("provider capability token limits are invalid"))
	}
	if err := p.CapabilityEvidence.Validate(capabilities); err != nil {
		problems = append(problems, err)
	}
	seenBindings := make(map[string]struct{}, len(p.Bindings))
	seenProfiles := make(map[ProviderProfileID]struct{}, len(p.Bindings))
	connectionGroup, connectionGroupKnown := ConnectionGroupForProfile(p.ProfileID)
	enabledBinding := false
	for _, binding := range p.Bindings {
		if _, duplicate := seenBindings[binding.ID]; duplicate {
			problems = append(problems, errors.New("provider profile binding ids must be unique"))
			continue
		}
		seenBindings[binding.ID] = struct{}{}
		if _, duplicate := seenProfiles[binding.ProfileID]; duplicate {
			problems = append(problems, errors.New("provider profile bindings must not repeat a profile"))
		}
		seenProfiles[binding.ProfileID] = struct{}{}
		enabledBinding = enabledBinding || binding.Enabled
		if err := binding.Validate(p.ID, p.Type, p.DeletedAt != nil); err != nil {
			problems = append(problems, err)
		}
		if binding.CredentialScheme != p.CredentialScheme {
			problems = append(problems, errors.New("provider profile binding credential scheme is incompatible with connection"))
		}
		if binding.AccessSurface != p.AccessSurface {
			problems = append(problems, errors.New("provider profile binding access surface is incompatible with connection"))
		}
		if bindingGroup, known := ConnectionGroupForProfile(binding.ProfileID); connectionGroupKnown && known && bindingGroup != connectionGroup {
			problems = append(problems, errors.New("provider profile binding connection group is incompatible with connection"))
		}
	}
	if p.Enabled && len(p.Bindings) != 0 && !enabledBinding {
		problems = append(problems, errors.New("enabled provider requires an enabled profile binding"))
	}
	if len(p.Bindings) != 0 {
		primary := p.Bindings[0]
		if primary.ProfileID != p.ProfileID || primary.AccessSurface != p.AccessSurface || primary.CredentialScheme != p.CredentialScheme {
			problems = append(problems, errors.New("provider legacy profile projection must match the primary binding"))
		}
		summary, evidence := BindingsCapabilitiesSummary(p.Bindings)
		if !ProviderCapabilitiesSubset(p.Capabilities, summary) || !ProviderCapabilitiesSubset(summary, p.Capabilities) {
			problems = append(problems, errors.New("provider capabilities must equal the profile binding summary"))
		}
		for name, value := range evidence {
			if p.CapabilityEvidence[name] != value {
				problems = append(problems, errors.New("provider capability evidence must equal the profile binding summary"))
				break
			}
		}
	} else if p.DeletedAt == nil && IsImmutableCapabilityProfile(p.ProfileID) &&
		!ProviderCapabilitiesSubset(p.Capabilities, DefaultProviderCapabilitiesForProfile(p.Type, p.ProfileID)) {
		// No explicit bindings: the legacy single-profile projection is the only
		// capability declaration there is, so the ceiling has to be checked
		// against it directly. With bindings present the equality check above
		// already forces the instance to match a set that Validate has bounded.
		problems = append(problems, errors.New("provider capabilities exceed the immutable operation profile"))
	}
	if p.MaxConcurrency < 0 {
		problems = append(problems, errors.New("provider max concurrency cannot be negative"))
	}
	if p.LastTestLatencyMillis < 0 || p.LastTestHealthyTargets < 0 || p.LastTestTotalTargets < 0 || p.LastTestHealthyTargets > p.LastTestTotalTargets {
		problems = append(problems, errors.New("provider test result is invalid"))
	}
	if p.LastTestEgressMode != "" && p.LastTestEgressMode != "direct" && p.LastTestEgressMode != "proxy" {
		problems = append(problems, errors.New("provider test egress mode is invalid"))
	}
	if p.LastTestProxyStatus < 0 || p.LastTestProxyStatus > 999 {
		problems = append(problems, errors.New("provider test proxy status is invalid"))
	}
	if p.LastTestStatus != "" {
		if p.LastTestStatus != DeploymentTestHealthy && p.LastTestStatus != DeploymentTestUnhealthy {
			problems = append(problems, errors.New("provider test status is invalid"))
		}
		if p.LastTestedAt == nil || p.LastTestRevision == 0 || p.LastTestTotalTargets == 0 {
			problems = append(problems, errors.New("provider test status requires timestamp, revision, and target count"))
		}
	}
	return errors.Join(problems...)
}

func validEgressProxyID(value string) bool {
	if value == "" {
		return true
	}
	if len(value) > 63 {
		return false
	}
	for index, character := range value {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' {
			continue
		}
		if index > 0 && (character == '.' || character == '_' || character == '-') {
			continue
		}
		return false
	}
	return true
}

// DefaultProviderCapabilities is what a provider type implies before a profile
// is chosen. Prefer DefaultProviderCapabilitiesForProfile: this one cannot see
// which profile a connection will run on, and for Anthropic it is deliberately
// narrower than the profile's own defaults. See providerTypeRow.
func DefaultProviderCapabilities(providerType ProviderType) ProviderCapabilities {
	return providerTypeIndex[providerType].LegacyDefaults
}

// DefaultProviderCapabilitiesForProfile is what a new connection on this profile
// starts with. An unregistered profile falls back to the type, which is what a
// caller that has not chosen one yet passes.
func DefaultProviderCapabilitiesForProfile(providerType ProviderType, profileID ProviderProfileID) ProviderCapabilities {
	if row, ok := profileIndex[profileID]; ok {
		return row.Defaults
	}
	return DefaultProviderCapabilities(providerType)
}

// MaxProviderCapabilitiesForProfile is the most a profile can be declared to do.
//
// It is deliberately not the same value as the defaults; see profileRow for why
// the two are separate columns of the table rather than one with a modifier.
func MaxProviderCapabilitiesForProfile(providerType ProviderType, profileID ProviderProfileID) ProviderCapabilities {
	if row, ok := profileIndex[profileID]; ok {
		return row.Ceiling
	}
	return DefaultProviderCapabilities(providerType)
}

// Deployment is a concrete model endpoint hosted by a Provider instance.
// Provider owns transport and credentials; Deployment owns model capabilities,
// price and target-level capacity. Routes reference Deployments and never
// duplicate Provider secrets or endpoint configuration.
type DeploymentTargetKind string

const (
	TargetModelID                      DeploymentTargetKind = "model_id"
	TargetAzureDeployment              DeploymentTargetKind = "azure_deployment"
	TargetBedrockFoundationModel       DeploymentTargetKind = "bedrock_foundation_model"
	TargetBedrockInferenceProfile      DeploymentTargetKind = "bedrock_inference_profile"
	TargetBedrockProvisionedThroughput DeploymentTargetKind = "bedrock_provisioned_throughput"
	TargetCustomEndpointModel          DeploymentTargetKind = "custom_endpoint_model"
)

// CapabilityReviewState tracks whether a deployment's stored capability
// snapshot still matches what the catalog and the running profile say. It is
// always derived from a live comparison, never stored on the deployment.
type CapabilityReviewState string

const (
	// CapabilityReviewCurrent means the snapshot still matches.
	CapabilityReviewCurrent CapabilityReviewState = "current"
	// CapabilityReviewAvailable means the catalog now establishes more than the
	// snapshot holds. Nothing is enabled by it; an operator reviews and retests.
	CapabilityReviewAvailable CapabilityReviewState = "review_available"
	// CapabilityReviewDrifted means the snapshot claims more than the catalog or
	// the running profile now supports. Drifted deployments are fail-closed.
	CapabilityReviewDrifted CapabilityReviewState = "drifted"
	// CapabilityReviewCatalogUnavailable means a signed snapshot remains the
	// runtime authority while no verified online/LKG catalog is available.
	CapabilityReviewCatalogUnavailable CapabilityReviewState = "catalog_unavailable"
)

func (s CapabilityReviewState) Valid() bool {
	switch s {
	case CapabilityReviewCurrent, CapabilityReviewAvailable, CapabilityReviewDrifted, CapabilityReviewCatalogUnavailable:
		return true
	default:
		return false
	}
}

// ModelCapabilitySnapshot is what was established about a model at the moment a
// deployment was saved. The request path reads this, never the live catalog: a
// catalog refresh must not be able to change what an enabled deployment does.
type ModelCapabilitySnapshot struct {
	ProviderModel string `json:"provider_model"`
	// CanonicalModelRef is the reviewed capability identity behind an upstream
	// alias such as an Azure Deployment. ProviderModel remains the invocation
	// identity and is never replaced by this value on the request path.
	CanonicalModelRef string `json:"canonical_model_ref,omitempty"`
	// ModelRevision is the per-model catalog digest this snapshot was taken
	// from. Drift is detected by comparing it, not the catalog-wide digest.
	ModelRevision string `json:"model_revision"`
	// FeatureRevision excludes numeric token-window metadata. The full model
	// revision still protects edits from stale metadata; this narrower digest is
	// what decides whether an immutable capability claim actually moved.
	FeatureRevision    string               `json:"feature_revision,omitempty"`
	CatalogRevision    string               `json:"catalog_revision,omitempty"`
	ResolutionRevision string               `json:"resolution_revision,omitempty"`
	ProviderRevision   uint64               `json:"provider_revision,omitempty"`
	TargetFingerprint  string               `json:"target_fingerprint,omitempty"`
	ClaimRevisions     []string             `json:"claim_revisions,omitempty"`
	Source             string               `json:"source"`
	Status             string               `json:"status"`
	CapturedAt         time.Time            `json:"captured_at"`
	Capabilities       ProviderCapabilities `json:"capabilities"`
	// Evidence is how well the source established each capability, bounded by
	// what that source is allowed to claim. It is separate from the deployment's
	// own CapabilityEvidence, which a successful test can raise: this records
	// what was established about the model, not what this deployment has since
	// demonstrated.
	Evidence CapabilityEvidenceSet `json:"evidence"`
}

// MaxEvidenceForCapabilitySource caps the evidence a claim from a source may
// carry. Writing something down confidently is not a verification, so only an
// actual probe reaches `verified`.
//
// It lives here rather than beside the catalog's Source type because both the
// storage layer and the catalog need it, and a second copy is how the two would
// come to disagree.
func MaxEvidenceForCapabilitySource(source string) CapabilityEvidence {
	switch source {
	case "verified_probe":
		return EvidenceVerified
	case "builtin_catalog", "provider_metadata", "signed_catalog", "operator_declared":
		return EvidenceDeclared
	default:
		return EvidenceUnsupported
	}
}

// SnapshotEvidence is what a snapshot's evidence must be, given what it claims
// and where the claim came from. The write path and the storage migration both
// call it, so a record written today and a record brought forward cannot end up
// describing the same facts differently.
func SnapshotEvidence(snapshot ModelCapabilitySnapshot) CapabilityEvidenceSet {
	return EvidenceForCapabilities(snapshot.Capabilities, MaxEvidenceForCapabilitySource(snapshot.Source))
}

// OperatorDisabledCapabilities is the set an operator has switched off: things
// the snapshot establishes that the deployment does not use, plus anything
// previously recorded as switched off and still not in use.
//
// The carry-forward is the reason this is stored rather than re-derived. A
// capability can leave the snapshot — the catalog narrows, the deployment is
// re-saved — and if the decision lived only in "snapshot minus enabled", it
// would vanish with it and the capability would be offered again as though the
// operator had never answered.
func OperatorDisabledCapabilities(snapshot ModelCapabilitySnapshot, capabilities ProviderCapabilities, previous []string) []string {
	disabled := make([]string, 0, len(capabilityNames))
	for _, name := range capabilityNames {
		if capabilityEnabled(capabilities, name) {
			continue
		}
		if capabilityEnabled(snapshot.Capabilities, name) || slices.Contains(previous, name) {
			disabled = append(disabled, name)
		}
	}
	if len(disabled) == 0 {
		return nil
	}
	return disabled
}

// DeclaredCapabilitySnapshot records an operator's own claim about a model.
// The revision still comes from the catalog — for a model it does not cover
// that is the digest of the "nothing established" entry, which is what later
// tells us the catalog has since started covering it.
func DeclaredCapabilitySnapshot(model, revision string, capabilities ProviderCapabilities, at time.Time) ModelCapabilitySnapshot {
	snapshot := ModelCapabilitySnapshot{
		ProviderModel: model, ModelRevision: revision,
		Source: "operator_declared", Status: "partial",
		CapturedAt: at, Capabilities: ProviderCapabilitiesWithoutTokenLimits(capabilities),
	}
	snapshot.Evidence = SnapshotEvidence(snapshot)
	return snapshot
}

func (s ModelCapabilitySnapshot) Validate(deployment Deployment) error {
	var problems []error
	if strings.TrimSpace(s.ProviderModel) == "" {
		problems = append(problems, errors.New("capability snapshot requires a provider model"))
	}
	if s.ProviderModel != deployment.ProviderModel {
		problems = append(problems, errors.New("capability snapshot model does not match the deployment"))
	}
	if strings.TrimSpace(s.Source) == "" || strings.TrimSpace(s.Status) == "" {
		problems = append(problems, errors.New("capability snapshot requires a source and status"))
	}
	if s.ModelRevision == "" {
		problems = append(problems, errors.New("capability snapshot requires a model revision"))
	}
	if s.CapturedAt.IsZero() {
		problems = append(problems, errors.New("capability snapshot requires a capture time"))
	}
	// The deployment may narrow the operations and protocol features that were
	// established, never exceed them. Token limits are deployment-owned runtime
	// guards rather than evidence-backed model capabilities, so they are allowed
	// to differ from the immutable capability snapshot.
	if !ProviderCapabilitiesSubsetIgnoringTokenLimits(deployment.Capabilities, s.Capabilities) {
		problems = append(problems, errors.New("deployment capabilities exceed the capability snapshot"))
	}
	// §5.2: evidence may not exceed the level its source is allowed to claim,
	// and may not describe a capability the snapshot does not establish.
	maximum := MaxEvidenceForCapabilitySource(s.Source)
	if len(s.Evidence) == 0 {
		problems = append(problems, errors.New("capability snapshot requires capability evidence"))
	}
	for name, value := range s.Evidence {
		if !slices.Contains(capabilityNames, name) {
			problems = append(problems, fmt.Errorf("capability snapshot evidence names unknown capability %q", name))
			continue
		}
		if value == EvidenceUnsupported {
			continue
		}
		if !capabilityEnabled(s.Capabilities, name) {
			problems = append(problems, fmt.Errorf("capability snapshot claims evidence for %q, which it does not establish", name))
		}
		if evidenceRankValue(value) > evidenceRankValue(maximum) {
			problems = append(problems, fmt.Errorf("capability snapshot evidence for %q exceeds what source %q may claim", name, s.Source))
		}
	}
	return errors.Join(problems...)
}

// evidenceRankValue orders the evidence tiers. It is deliberately total: an
// unrecognised value ranks below unsupported, so a record carrying one fails the
// comparison rather than passing it.
func evidenceRankValue(value CapabilityEvidence) int {
	switch value {
	case EvidenceVerified:
		return 2
	case EvidenceDeclared:
		return 1
	case EvidenceUnsupported:
		return 0
	default:
		return -1
	}
}

type Deployment struct {
	ID                      string                `json:"id"`
	Name                    string                `json:"name"`
	ProviderID              string                `json:"provider_id"`
	ProviderModel           string                `json:"provider_model"`
	TargetKind              DeploymentTargetKind  `json:"target_kind,omitempty"`
	AccessSurface           AccessSurface         `json:"access_surface"`
	ProfileID               ProviderProfileID     `json:"profile_id"`
	BindingID               string                `json:"binding_id,omitempty"`
	Region                  string                `json:"region"`
	Capabilities            ProviderCapabilities  `json:"capabilities"`
	CapabilityEvidence      CapabilityEvidenceSet `json:"capability_evidence"`
	InputMicrosPerMillion   int64                 `json:"input_micros_per_million"`
	OutputMicrosPerMillion  int64                 `json:"output_micros_per_million"`
	FixedRequestMicrosUSD   int64                 `json:"fixed_request_micros_usd"`
	MaxConcurrency          int64                 `json:"max_concurrency"`
	Enabled                 bool                  `json:"enabled"`
	LastTestStatus          DeploymentTestStatus  `json:"last_test_status,omitempty"`
	LastTestedAt            *time.Time            `json:"last_tested_at,omitempty"`
	LastTestLatencyMillis   int64                 `json:"last_test_latency_millis,omitempty"`
	LastTestErrorClass      string                `json:"last_test_error_class,omitempty"`
	LastTestRevision        uint64                `json:"last_test_revision,omitempty"`
	LastTestRuntimeID       string                `json:"last_test_runtime_id,omitempty"`
	CreatedAt               time.Time             `json:"created_at"`
	UpdatedAt               time.Time             `json:"updated_at"`
	Revision                uint64                `json:"revision"`
	DeletedAt               *time.Time            `json:"deleted_at,omitempty"`
	PricingQuarantined      bool                  `json:"pricing_quarantined,omitempty"`
	PricingQuarantineReason string                `json:"pricing_quarantine_reason,omitempty"`

	// ModelCapabilitySnapshot is stored; the review state is not. Review state is
	// a comparison against the catalog and the running profile, both of which can
	// move without this record being rewritten, so persisting it would only ever
	// record what was true at the last write. It is derived wherever it is needed.
	ModelCapabilitySnapshot ModelCapabilitySnapshot `json:"model_capability_snapshot"`
	// OperatorDisabled names capabilities the operator switched off. Storing
	// only the retained set makes "the operator turned this off" and "nothing
	// ever established it" the same absence, and they call for opposite
	// treatment: one should not be offered again, the other should.
	OperatorDisabled []string `json:"operator_disabled,omitempty"`
}

type DeploymentTestStatus string

const (
	DeploymentTestHealthy   DeploymentTestStatus = "healthy"
	DeploymentTestUnhealthy DeploymentTestStatus = "unhealthy"
)

func (d *Deployment) GetRevision() uint64      { return d.Revision }
func (d *Deployment) SetRevision(value uint64) { d.Revision = value }

func (d Deployment) Validate() error {
	var problems []error
	if d.ID == "" {
		problems = append(problems, errors.New("deployment id is required"))
	}
	if strings.TrimSpace(d.Name) == "" {
		problems = append(problems, errors.New("deployment name is required"))
	}
	if d.ProviderID == "" {
		problems = append(problems, errors.New("deployment provider id is required"))
	}
	if strings.TrimSpace(d.ProviderModel) == "" {
		problems = append(problems, errors.New("deployment provider model is required"))
	}
	if d.TargetKind != "" {
		switch d.TargetKind {
		case TargetModelID, TargetAzureDeployment, TargetBedrockFoundationModel,
			TargetBedrockInferenceProfile, TargetBedrockProvisionedThroughput, TargetCustomEndpointModel:
		default:
			problems = append(problems, errors.New("deployment target kind is invalid"))
		}
	}
	if strings.TrimSpace(string(d.AccessSurface)) == "" || strings.TrimSpace(string(d.ProfileID)) == "" {
		problems = append(problems, errors.New("deployment access surface and profile are required"))
	}
	if isRegionalProfile(d.ProfileID) && strings.TrimSpace(d.Region) == "" {
		problems = append(problems, errors.New("regional deployment requires region"))
	}
	if !d.Capabilities.AnyOperation() {
		problems = append(problems, errors.New("deployment must declare at least one operation capability"))
	}
	if (d.Capabilities.Streaming || d.Capabilities.Tools || d.Capabilities.Vision || d.Capabilities.JSONObject ||
		d.Capabilities.StructuredOutputs || d.Capabilities.DeveloperRole || d.Capabilities.Reasoning ||
		d.Capabilities.StreamUsage || d.Capabilities.ProviderExecutedTools) && !d.Capabilities.Chat {
		problems = append(problems, errors.New("deployment chat features require chat capability"))
	}
	if d.Capabilities.StreamUsage && !d.Capabilities.Streaming {
		problems = append(problems, errors.New("deployment stream usage requires streaming capability"))
	}
	if d.InputMicrosPerMillion < 0 || d.OutputMicrosPerMillion < 0 || d.FixedRequestMicrosUSD < 0 {
		problems = append(problems, errors.New("deployment prices cannot be negative"))
	}
	if d.MaxConcurrency < 0 {
		problems = append(problems, errors.New("deployment max concurrency cannot be negative"))
	}
	if d.LastTestLatencyMillis < 0 {
		problems = append(problems, errors.New("deployment test latency cannot be negative"))
	}
	if d.LastTestStatus != "" {
		if d.LastTestStatus != DeploymentTestHealthy && d.LastTestStatus != DeploymentTestUnhealthy {
			problems = append(problems, errors.New("deployment test status is invalid"))
		}
		if d.LastTestedAt == nil || d.LastTestRevision == 0 {
			problems = append(problems, errors.New("deployment test status requires timestamp and revision"))
		}
	}
	if d.Capabilities.MaxContextTokens < 0 || d.Capabilities.MaxOutputTokens < 0 ||
		(d.Capabilities.MaxContextTokens > 0 && d.Capabilities.MaxOutputTokens > d.Capabilities.MaxContextTokens) {
		problems = append(problems, errors.New("deployment capability token limits are invalid"))
	}
	if err := d.CapabilityEvidence.Validate(d.Capabilities); err != nil {
		problems = append(problems, err)
	}
	if err := d.ModelCapabilitySnapshot.Validate(d); err != nil {
		problems = append(problems, err)
	}
	for _, name := range d.OperatorDisabled {
		if !slices.Contains(capabilityNames, name) {
			problems = append(problems, fmt.Errorf("deployment names unknown disabled capability %q", name))
			continue
		}
		// A capability cannot be both switched off and in use. Allowing it would
		// make the record say two things and leave every reader to pick one.
		if capabilityEnabled(d.Capabilities, name) {
			problems = append(problems, fmt.Errorf("deployment lists %q as switched off while using it", name))
		}
	}
	return errors.Join(problems...)
}

func (c ProviderCapabilities) AnyOperation() bool {
	return c.Chat || c.Embeddings || c.Moderations || c.Images || c.Transcriptions || c.Speech || c.Files || c.Batches || c.Rerank || c.AsyncGenerate
}

func isRegionalProfile(id ProviderProfileID) bool {
	return id == ProfileBedrockConverseText || id == ProfileBedrockInvokeTitanEmbedV2 || id == ProfileBedrockInvokeTitanImageV2 || id == ProfileBedrockAgentRerankCohere35 || id == ProfileBedrockAsyncNovaReel
}

type Route struct {
	ID          string `json:"id"`
	PublicModel string `json:"public_model"`
	// A route names a deployment and nothing else about the upstream. It used
	// to be able to carry a provider and model directly, which meant a route
	// could reach a provider without a deployment's versioned price, health
	// probe, capability snapshot or concurrency limit behind it.
	DeploymentID          string               `json:"deployment_id"`
	Priority              int                  `json:"priority"`
	Strategy              string               `json:"strategy"`
	Enabled               bool                 `json:"enabled"`
	LastTestStatus        DeploymentTestStatus `json:"last_test_status,omitempty"`
	LastTestedAt          *time.Time           `json:"last_tested_at,omitempty"`
	LastTestLatencyMillis int64                `json:"last_test_latency_millis,omitempty"`
	LastTestErrorClass    string               `json:"last_test_error_class,omitempty"`
	LastTestRevision      uint64               `json:"last_test_revision,omitempty"`
	LastTestRuntimeID     string               `json:"last_test_runtime_id,omitempty"`
	CreatedAt             time.Time            `json:"created_at"`
	UpdatedAt             time.Time            `json:"updated_at"`
	Revision              uint64               `json:"revision"`
	DeletedAt             *time.Time           `json:"deleted_at,omitempty"`
}

func (r *Route) GetRevision() uint64      { return r.Revision }
func (r *Route) SetRevision(value uint64) { r.Revision = value }

func (r Route) Validate() error {
	var problems []error
	if r.ID == "" {
		problems = append(problems, errors.New("route id is required"))
	}
	if strings.TrimSpace(r.PublicModel) == "" {
		problems = append(problems, errors.New("route public model is required"))
	}
	if r.DeploymentID == "" {
		problems = append(problems, errors.New("route deployment id is required"))
	}
	if r.Priority < 0 {
		problems = append(problems, errors.New("route priority cannot be negative"))
	}
	if r.Strategy != "" && r.Strategy != "ordered" && r.Strategy != "round_robin" {
		problems = append(problems, errors.New("route strategy must be ordered or round_robin"))
	}
	if r.LastTestLatencyMillis < 0 {
		problems = append(problems, errors.New("route test latency cannot be negative"))
	}
	if r.LastTestStatus != "" {
		if r.LastTestStatus != DeploymentTestHealthy && r.LastTestStatus != DeploymentTestUnhealthy {
			problems = append(problems, errors.New("route test status is invalid"))
		}
		if r.LastTestedAt == nil || r.LastTestRevision == 0 {
			problems = append(problems, errors.New("route test status requires timestamp and revision"))
		}
	}
	return errors.Join(problems...)
}

type TokenGuardPolicy struct {
	ID                              string        `json:"id"`
	Name                            string        `json:"name"`
	Enabled                         bool          `json:"enabled"`
	Action                          string        `json:"action"`
	RequestTokens                   int64         `json:"request_tokens"`
	TokensPerMinute                 int64         `json:"tokens_per_minute"`
	CostMicrosPerMinute             int64         `json:"cost_micros_per_minute"`
	ErrorRate                       float64       `json:"error_rate"`
	MinimumSamples                  int64         `json:"minimum_samples"`
	Concurrency                     int64         `json:"concurrency"`
	UniqueIPsPerMinute              int64         `json:"unique_ips_per_minute"`
	ViolationsBeforeBlock           int64         `json:"violations_before_block"`
	BlockTTL                        time.Duration `json:"block_ttl"`
	Cooldown                        time.Duration `json:"cooldown"`
	EWMAEnabled                     bool          `json:"ewma_enabled"`
	EWMAAlpha                       float64       `json:"ewma_alpha"`
	EWMAMultiplier                  float64       `json:"ewma_multiplier"`
	EWMAMinimumSamples              int64         `json:"ewma_minimum_samples"`
	EWMAWarmup                      time.Duration `json:"ewma_warmup"`
	EWMAEvaluationWindow            time.Duration `json:"ewma_evaluation_window"`
	EWMACooldown                    time.Duration `json:"ewma_cooldown"`
	EWMAAbsoluteRPM                 int64         `json:"ewma_absolute_rpm"`
	EWMAAbsoluteTPM                 int64         `json:"ewma_absolute_tpm"`
	EWMAAbsoluteTokensPerRequest    float64       `json:"ewma_absolute_tokens_per_request"`
	EWMAAbsoluteCostMicrosPerMinute int64         `json:"ewma_absolute_cost_micros_per_minute"`
	CreatedAt                       time.Time     `json:"created_at"`
	UpdatedAt                       time.Time     `json:"updated_at"`
	Revision                        uint64        `json:"revision"`
	DeletedAt                       *time.Time    `json:"deleted_at,omitempty"`
}

type AlertWebhook struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	URL          string     `json:"url"`
	AllowedHosts []string   `json:"allowed_hosts"`
	HeaderName   string     `json:"header_name"`
	CredentialID string     `json:"credential_id,omitempty"`
	Enabled      bool       `json:"enabled"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	Revision     uint64     `json:"revision"`
	DeletedAt    *time.Time `json:"deleted_at,omitempty"`
}

func (w *AlertWebhook) GetRevision() uint64      { return w.Revision }
func (w *AlertWebhook) SetRevision(value uint64) { w.Revision = value }

func (w AlertWebhook) Validate() error {
	var problems []error
	if w.ID == "" {
		problems = append(problems, errors.New("alert webhook id is required"))
	}
	if strings.TrimSpace(w.Name) == "" {
		problems = append(problems, errors.New("alert webhook name is required"))
	}
	if strings.TrimSpace(w.URL) == "" {
		problems = append(problems, errors.New("alert webhook URL is required"))
	}
	if len(w.AllowedHosts) == 0 {
		problems = append(problems, errors.New("alert webhook allowed hosts must not be empty"))
	}
	if w.CredentialID != "" {
		switch strings.ToLower(w.HeaderName) {
		case "authorization", "x-webhook-token":
		default:
			problems = append(problems, errors.New("alert webhook secret header is not allowed"))
		}
	} else if w.HeaderName != "" {
		problems = append(problems, errors.New("alert webhook header requires a credential"))
	}
	return errors.Join(problems...)
}

func (p *TokenGuardPolicy) GetRevision() uint64      { return p.Revision }
func (p *TokenGuardPolicy) SetRevision(value uint64) { p.Revision = value }

func (p TokenGuardPolicy) Validate() error {
	var problems []error
	if p.ID == "" {
		problems = append(problems, errors.New("token guard policy id is required"))
	}
	if strings.TrimSpace(p.Name) == "" {
		problems = append(problems, errors.New("token guard policy name is required"))
	}
	switch p.Action {
	case "observe", "alert", "temporary_block":
	default:
		problems = append(problems, errors.New("token guard action must be observe, alert, or temporary_block"))
	}
	for name, value := range map[string]int64{
		"request_tokens": p.RequestTokens, "tokens_per_minute": p.TokensPerMinute,
		"cost_micros_per_minute": p.CostMicrosPerMinute, "minimum_samples": p.MinimumSamples,
		"concurrency": p.Concurrency, "unique_ips_per_minute": p.UniqueIPsPerMinute,
		"violations_before_block": p.ViolationsBeforeBlock,
	} {
		if value < 0 {
			problems = append(problems, errors.New(name+" cannot be negative"))
		}
	}
	if p.ErrorRate < 0 || p.ErrorRate > 1 {
		problems = append(problems, errors.New("error_rate must be between 0 and 1"))
	}
	if p.Action == "temporary_block" {
		if p.ViolationsBeforeBlock < 2 {
			problems = append(problems, errors.New("temporary block requires at least two violations"))
		}
		if p.BlockTTL <= 0 || p.Cooldown <= 0 {
			problems = append(problems, errors.New("temporary block TTL and cooldown must be positive"))
		}
	}
	if p.EWMAEnabled {
		if p.EWMAAlpha <= 0 || p.EWMAAlpha > 1 {
			problems = append(problems, errors.New("ewma_alpha must be greater than 0 and at most 1"))
		}
		if p.EWMAMultiplier <= 1 {
			problems = append(problems, errors.New("ewma_multiplier must be greater than 1"))
		}
		if p.EWMAMinimumSamples < 10 {
			problems = append(problems, errors.New("ewma_minimum_samples must be at least 10"))
		}
		if p.EWMAEvaluationWindow < 10*time.Second || p.EWMAEvaluationWindow > 5*time.Minute ||
			p.EWMAEvaluationWindow%(10*time.Second) != 0 {
			problems = append(problems, errors.New("ewma_evaluation_window must be a 10-second multiple between 10 seconds and 5 minutes"))
		}
		if p.EWMAWarmup < p.EWMAEvaluationWindow || p.EWMACooldown <= 0 {
			problems = append(problems, errors.New("ewma_warmup must cover an evaluation window and ewma_cooldown must be positive"))
		}
		if p.EWMAAbsoluteRPM < 0 || p.EWMAAbsoluteTPM < 0 || p.EWMAAbsoluteTokensPerRequest < 0 || p.EWMAAbsoluteCostMicrosPerMinute < 0 {
			problems = append(problems, errors.New("EWMA absolute floors cannot be negative"))
		}
		if p.EWMAAbsoluteRPM == 0 && p.EWMAAbsoluteTPM == 0 && p.EWMAAbsoluteTokensPerRequest == 0 && p.EWMAAbsoluteCostMicrosPerMinute == 0 {
			problems = append(problems, errors.New("EWMA requires at least one absolute floor"))
		}
	}
	return errors.Join(problems...)
}

func (k *GatewayKey) GetRevision() uint64      { return k.Revision }
func (k *GatewayKey) SetRevision(value uint64) { k.Revision = value }

func (k GatewayKey) Validate() error {
	var problems []error
	if k.ID == "" {
		problems = append(problems, errors.New("gateway key id is required"))
	}
	if k.ProjectID == "" {
		problems = append(problems, errors.New("gateway key project id is required"))
	}
	if strings.TrimSpace(k.Name) == "" {
		problems = append(problems, errors.New("gateway key name is required"))
	}
	if k.HashVersion != 1 {
		problems = append(problems, errors.New("unsupported gateway key hash version"))
	}
	seenScopes := make(map[GatewayScope]struct{}, len(k.Scopes))
	for _, scope := range k.Scopes {
		if !ValidGatewayScope(scope) {
			problems = append(problems, errors.New("gateway key scope is invalid"))
			continue
		}
		if _, repeated := seenScopes[scope]; repeated {
			problems = append(problems, errors.New("gateway key scope is repeated"))
		}
		seenScopes[scope] = struct{}{}
	}
	// Discovery enumerates the aliases an inference key may call. Without the
	// inference grant there is no such set, so accepting discovery by itself
	// creates a credential that can never exercise the permission it names.
	// Unset legacy scopes remain inference-only through EffectiveGatewayScopes.
	// Tombstones retain the old scopes for audit. Allowing a pre-fix invalid
	// record to be tombstoned is the safe migration path: it stays visible to
	// Admin until the operator revokes and reissues it, without granting the
	// missing inference permission automatically.
	if _, discovery := seenScopes[GatewayScopeDiscovery]; discovery && k.DeletedAt == nil {
		if _, inference := seenScopes[GatewayScopeInference]; !inference {
			problems = append(problems, errors.New("gateway key discovery scope requires inference scope"))
		}
	}
	return errors.Join(problems...)
}
