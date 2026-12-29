// Package model holds the types shared by the parsers, compiler and MCP server.
package model

type Protocol string

const (
	ProtocolREST Protocol = "rest"
	ProtocolSOAP Protocol = "soap"
)

// SafetyTier says how risky a tool is. Only SafetyRead tools run without a licence.
type SafetyTier string

const (
	SafetyRead         SafetyTier = "read"
	SafetyUpdate       SafetyTier = "update"
	SafetyCreateDelete SafetyTier = "create_delete"
)

// ParamMapping says where a tool argument goes in the upstream request.
// Location is path, query, header, cookie, body, form, or rawbody (the whole body).
type ParamMapping struct {
	Name     string `json:"name"`           // the tool argument
	Wire     string `json:"wire,omitempty"` // the upstream's name for it, when different
	Location string `json:"location"`
	Required bool   `json:"required,omitempty"`
	Type     string `json:"type,omitempty"`
	// AllowEmpty is set when the spec says that an empty value means something.
	AllowEmpty bool   `json:"allowEmpty,omitempty"`
	Join       string `json:"join,omitempty"` // separator for lists; empty repeats the key; JoinDeep for key[sub]=value
}

// JoinDeep writes nested values as key[sub]=value.
const JoinDeep = "deep"

func (p ParamMapping) WireName() string {
	if p.Wire != "" {
		return p.Wire
	}
	return p.Name
}

// SnapshotRef is the read that captures state before a write.
type SnapshotRef struct {
	ToolName          string `json:"toolName" yaml:"tool"`
	MethodOrOperation string `json:"methodOrOperation" yaml:"operation"`
	Path              string `json:"path,omitempty" yaml:"path,omitempty"`
	ConcurrencyHeader string `json:"concurrencyHeader,omitempty" yaml:"concurrency_header,omitempty"`
}

// RollbackRef is the suggested way to undo a write. It is a proposal until a person approves it.
type RollbackRef struct {
	ToolName          string `json:"toolName,omitempty" yaml:"tool,omitempty"`
	MethodOrOperation string `json:"methodOrOperation" yaml:"operation"`
	Path              string `json:"path,omitempty" yaml:"path,omitempty"`
	RestoreFromSnap   bool   `json:"restoreFromSnapshot,omitempty" yaml:"restore_from_snapshot,omitempty"`
	Notes             string `json:"notes,omitempty" yaml:"notes,omitempty"`
}

// SOAPField is one element of a SOAP request. Order matters: xsd:sequence is positional.
type SOAPField struct {
	Name      string      `json:"name"`
	Namespace string      `json:"namespace,omitempty"` // empty when the schema leaves local elements unqualified
	Repeated  bool        `json:"repeated,omitempty"`
	Fields    []SOAPField `json:"fields,omitempty"`
}

// SOAPCall is everything needed to build the envelope for one operation.
type SOAPCall struct {
	Version   string      `json:"version"` // "1.1" or "1.2"
	Action    string      `json:"action,omitempty"`
	Element   string      `json:"element"`
	Namespace string      `json:"namespace,omitempty"`
	Fields    []SOAPField `json:"fields,omitempty"`
}

type ToolDef struct {
	Name        string         `json:"name"`
	SourceSpec  string         `json:"sourceSpec"` // file name of the spec, also the key under upstreams in safebridge.yaml
	Description string         `json:"description"`
	Protocol    Protocol       `json:"protocol"`
	Safety      SafetyTier     `json:"safety"`
	ReadOnly    bool           `json:"readOnly"`
	AsyncTask   bool           `json:"asyncTask,omitempty"`
	Method      string         `json:"method"` // HTTP method, or the SOAP operation name
	BaseURL     string         `json:"baseUrl"`
	OwnServer   string         `json:"ownServer,omitempty"` // the operation's own server, absolute or relative, when it is not the spec's
	Path        string         `json:"path,omitempty"`
	Params      []ParamMapping `json:"params,omitempty"`
	ContentType string         `json:"contentType,omitempty"` // of a JSON body, when the spec names one
	SOAP        *SOAPCall      `json:"soap,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`

	// MayBeEmpty and MayLackID hold the write policy's allow_empty and allow_without_id while serving.
	MayBeEmpty []string `json:"-"`
	MayLackID  bool     `json:"-"`

	SuggestedSnapshot *SnapshotRef `json:"suggestedSnapshot,omitempty"`
	SuggestedRollback *RollbackRef `json:"suggestedRollback,omitempty"`
	Warnings          []string     `json:"warnings,omitempty"`
}

// CompiledCatalog is what `compile` writes and `serve` loads.
type CompiledCatalog struct {
	CatalogVersion  int        `json:"catalogVersion"`
	ProtocolVersion string     `json:"protocolVersion"`
	Mode            string     `json:"mode"`
	TTLMs           int        `json:"ttlMs"`
	Sources         []string   `json:"sources"` // every spec compiled in, including those whose tools were all left out
	Specs           []SpecInfo `json:"specs,omitempty"`
	Tools           []ToolDef  `json:"tools"`
}

// SpecInfo is what compile learned about one input file, for tools that show it to people.
type SpecInfo struct {
	File        string       `json:"file"`
	Format      string       `json:"format"`
	LeftOut     []string     `json:"leftOut,omitempty"`
	Credentials []Credential `json:"credentials,omitempty"`
}

// Credential is one secret the upstream asks for. In is "headers" or "query", the key under upstreams in safebridge.yaml.
type Credential struct {
	In   string `json:"in"`
	Name string `json:"name"`
}

// SafeWriteConfig is safebridge.yaml.
type SafeWriteConfig struct {
	Version   int                    `yaml:"version"`
	Upstreams map[string]Upstream    `yaml:"upstreams,omitempty"`
	Overrides map[string]string      `yaml:"overrides,omitempty"` // tool name to "read" or "write"
	Writes    map[string]WritePolicy `yaml:"writes"`
}

// Upstream overrides where a spec's calls go. Values may use ${ENV_VAR}.
type Upstream struct {
	BaseURL string            `yaml:"base_url,omitempty"`
	Servers map[string]string `yaml:"servers,omitempty"` // replaces the server of operations that have their own
	Headers map[string]string `yaml:"headers,omitempty"`
	Query   map[string]string `yaml:"query,omitempty"` // for systems that take their API key in the address
}

// WritePolicy is the reviewed contract for one write tool. Unapproved writes never run.
type WritePolicy struct {
	Approved    bool         `yaml:"approved"`
	Safety      SafetyTier   `yaml:"safety"`
	PreSnapshot *SnapshotRef `yaml:"pre_snapshot"`
	// NoSnapshotOK is the reviewer saying that this write may run although nothing records the state before it.
	NoSnapshotOK bool `yaml:"allow_without_snapshot,omitempty"`
	// AllowEmpty names the IDs, lists and objects that this write may send empty, or leave out. Nested: outer.inner.
	AllowEmpty []string `yaml:"allow_empty,omitempty"`
	// NoIDOK is the reviewer saying that this write may run without naming a record, such as a PUT that creates one.
	NoIDOK   bool         `yaml:"allow_without_id,omitempty"`
	Rollback *RollbackRef `yaml:"rollback"`
}
