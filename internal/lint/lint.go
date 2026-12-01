// Package lint implements a static pre-flight release policy analyzer for
// CellApp manifests. It catches unsafe rollout configurations in CI/presubmit
// before they ever reach a cluster and emits text, JSON, or SARIF v2.1.0 output.
package lint

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Severity classifies a lint diagnostic.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Finding is a single static-analysis diagnostic against a CellApp manifest.
type Finding struct {
	RuleID   string   `json:"ruleId"`
	Severity Severity `json:"severity"`
	File     string   `json:"file"`
	Line     int      `json:"line"`
	Resource string   `json:"resource"`
	Message  string   `json:"message"`
}

// Manifest is the subset of a CellApp YAML document inspected by the linter.
type Manifest struct {
	Kind              string
	Name              string
	Namespace         string
	File              string
	StartLine         int
	Image             string
	ImageLine         int
	Replicas          *int
	ReplicasLine      int
	Port              *int
	PortLine          int
	AutoRollback      *bool
	AutoRollbackLine  int
	RollbackWaiver    string
	RestartThreshold  *int
	RestartLine       int
	MaxErrorRate      *float64
	MaxP99LatencyMs   *float64
	MinSamples        *int64
	SLOLine           int
}

// Options controls linter strictness.
type Options struct {
	// Strict promotes warnings (e.g. single-replica SPOF) to errors for release gating.
	Strict bool
}

// ParseYAML parses one or more YAML documents separated by "---" into Manifests
// using zero external dependencies so the analyzer stays self-contained and fast.
func ParseYAML(filename, content string) []Manifest {
	lines := strings.Split(content, "\n")
	var docs []Manifest

	var cur *Manifest
	section := ""
	subSection := ""

	flush := func() {
		if cur != nil && (cur.Kind != "" || cur.Name != "" || cur.Image != "") {
			if cur.Namespace == "" {
				cur.Namespace = "default"
			}
			docs = append(docs, *cur)
		}
		cur = nil
		section = ""
		subSection = ""
	}

	for idx, raw := range lines {
		lineNum := idx + 1
		// Strip inline comments outside quotes
		trimmed := strings.TrimSpace(stripComment(raw))
		if trimmed == "" {
			continue
		}
		if trimmed == "---" {
			flush()
			continue
		}
		if cur == nil {
			cur = &Manifest{File: filename, StartLine: lineNum}
		}

		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		key, val, ok := splitKV(trimmed)
		if !ok {
			continue
		}
		val = trimQuotes(val)

		if indent == 0 {
			section = key
			subSection = ""
			if key == "kind" {
				cur.Kind = val
			}
			continue
		}

		if section == "metadata" {
			if indent == 2 {
				subSection = key
				switch key {
				case "name":
					cur.Name = val
				case "namespace":
					cur.Namespace = val
				}
			} else if indent >= 4 && subSection == "annotations" {
				if key == "cellguard.dev/rollback-waiver" {
					cur.RollbackWaiver = val
				}
			}
			continue
		}

		if section == "spec" {
			if indent == 2 {
				subSection = key
				switch key {
				case "image":
					cur.Image = val
					cur.ImageLine = lineNum
				case "replicas":
					if n, err := strconv.Atoi(val); err == nil {
						cur.Replicas = &n
						cur.ReplicasLine = lineNum
					}
				case "port":
					if n, err := strconv.Atoi(val); err == nil {
						cur.Port = &n
						cur.PortLine = lineNum
					}
				case "autoRollback":
					if b, err := strconv.ParseBool(val); err == nil {
						cur.AutoRollback = &b
						cur.AutoRollbackLine = lineNum
					}
				case "restartThreshold":
					if n, err := strconv.Atoi(val); err == nil {
						cur.RestartThreshold = &n
						cur.RestartLine = lineNum
					}
				case "sloGate":
					cur.SLOLine = lineNum
				}
			} else if indent >= 4 && subSection == "sloGate" {
				if cur.SLOLine == 0 {
					cur.SLOLine = lineNum
				}
				switch key {
				case "maxErrorRate":
					if f, err := strconv.ParseFloat(val, 64); err == nil {
						cur.MaxErrorRate = &f
					}
				case "maxP99LatencyMs":
					if f, err := strconv.ParseFloat(val, 64); err == nil {
						cur.MaxP99LatencyMs = &f
					}
				case "minSamples":
					if n, err := strconv.ParseInt(val, 10, 64); err == nil {
						cur.MinSamples = &n
					}
				}
			}
		}
	}
	flush()
	return docs
}

// Check evaluates all release-safety rules across a batch of parsed manifests.
func Check(manifests []Manifest, opts Options) []Finding {
	var findings []Finding
	seen := make(map[string]string, len(manifests))

	warnOrErr := SeverityWarning
	if opts.Strict {
		warnOrErr = SeverityError
	}

	for _, m := range manifests {
		if m.Kind != "" && m.Kind != "CellApp" {
			continue
		}
		resName := m.Namespace + "/" + m.Name
		if m.Name == "" {
			resName = m.Namespace + "/<unnamed>"
		}

		// CG007: Duplicate resource identity in rollout bundle
		if m.Name != "" {
			if prevFile, dup := seen[resName]; dup {
				findings = append(findings, Finding{
					RuleID:   "CG007",
					Severity: SeverityError,
					File:     m.File,
					Line:     m.StartLine,
					Resource: resName,
					Message:  fmt.Sprintf("duplicate CellApp %s (already declared in %s)", resName, prevFile),
				})
			} else {
				seen[resName] = m.File
			}
		}

		// CG001: Mutable :latest or untagged image
		if m.Image == "" {
			findings = append(findings, Finding{
				RuleID:   "CG001",
				Severity: SeverityError,
				File:     m.File,
				Line:     nonZero(m.ImageLine, m.StartLine),
				Resource: resName,
				Message:  "spec.image is required and must be pinned to a version tag or @sha256 digest",
			})
		} else if !isPinnedImage(m.Image) {
			findings = append(findings, Finding{
				RuleID:   "CG001",
				Severity: SeverityError,
				File:     m.File,
				Line:     nonZero(m.ImageLine, m.StartLine),
				Resource: resName,
				Message:  fmt.Sprintf("spec.image %q uses mutable :latest or omits a pinned tag/digest", m.Image),
			})
		}

		// CG002: Valid port range
		if m.Port != nil && (*m.Port < 1 || *m.Port > 65535) {
			findings = append(findings, Finding{
				RuleID:   "CG002",
				Severity: SeverityError,
				File:     m.File,
				Line:     m.PortLine,
				Resource: resName,
				Message:  fmt.Sprintf("spec.port %d is outside valid TCP port range 1..65535", *m.Port),
			})
		}

		// CG003: Single-replica SPOF warning (error in strict mode)
		if m.Replicas != nil && *m.Replicas == 1 {
			findings = append(findings, Finding{
				RuleID:   "CG003",
				Severity: warnOrErr,
				File:     m.File,
				Line:     m.ReplicasLine,
				Resource: resName,
				Message:  "spec.replicas=1 creates a single point of failure during cell drains; use >= 2 for HA",
			})
		}

		// CG004: autoRollback disabled without break-glass waiver
		if m.AutoRollback != nil && !*m.AutoRollback && strings.TrimSpace(m.RollbackWaiver) == "" {
			findings = append(findings, Finding{
				RuleID:   "CG004",
				Severity: SeverityError,
				File:     m.File,
				Line:     m.AutoRollbackLine,
				Resource: resName,
				Message:  "spec.autoRollback=false requires annotation cellguard.dev/rollback-waiver",
			})
		}

		// CG005: Excessive restart threshold delays quarantine
		if m.RestartThreshold != nil && (*m.RestartThreshold < 1 || *m.RestartThreshold > 5) {
			sev := warnOrErr
			if *m.RestartThreshold < 1 {
				sev = SeverityError
			}
			findings = append(findings, Finding{
				RuleID:   "CG005",
				Severity: sev,
				File:     m.File,
				Line:     m.RestartLine,
				Resource: resName,
				Message:  fmt.Sprintf("spec.restartThreshold=%d should be in [1..5] to quarantine crash loops promptly", *m.RestartThreshold),
			})
		}

		// CG006: SLO gate bounds validation
		if m.MaxErrorRate != nil && (*m.MaxErrorRate <= 0 || *m.MaxErrorRate > 1.0) {
			findings = append(findings, Finding{
				RuleID:   "CG006",
				Severity: SeverityError,
				File:     m.File,
				Line:     nonZero(m.SLOLine, m.StartLine),
				Resource: resName,
				Message:  fmt.Sprintf("spec.sloGate.maxErrorRate=%.4f must be in (0, 1]", *m.MaxErrorRate),
			})
		}
		if m.MaxP99LatencyMs != nil && *m.MaxP99LatencyMs <= 0 {
			findings = append(findings, Finding{
				RuleID:   "CG006",
				Severity: SeverityError,
				File:     m.File,
				Line:     nonZero(m.SLOLine, m.StartLine),
				Resource: resName,
				Message:  fmt.Sprintf("spec.sloGate.maxP99LatencyMs=%.1f must be > 0", *m.MaxP99LatencyMs),
			})
		}
		if m.MinSamples != nil && *m.MinSamples < 10 {
			findings = append(findings, Finding{
				RuleID:   "CG006",
				Severity: SeverityError,
				File:     m.File,
				Line:     nonZero(m.SLOLine, m.StartLine),
				Resource: resName,
				Message:  fmt.Sprintf("spec.sloGate.minSamples=%d must be >= 10 to avoid noisy canary decisions", *m.MinSamples),
			})
		}
	}

	return findings
}

// HasErrors reports whether any finding has SeverityError.
func HasErrors(findings []Finding) bool {
	for _, f := range findings {
		if f.Severity == SeverityError {
			return true
		}
	}
	return false
}

// FormatSARIF renders findings as a SARIF v2.1.0 document for CI/GitHub Code Scanning.
func FormatSARIF(findings []Finding) ([]byte, error) {
	type sarifMsg struct {
		Text string `json:"text"`
	}
	type sarifRegion struct {
		StartLine int `json:"startLine"`
	}
	type sarifArtifact struct {
		URI string `json:"uri"`
	}
	type sarifPhysLoc struct {
		ArtifactLocation sarifArtifact `json:"artifactLocation"`
		Region           sarifRegion   `json:"region"`
	}
	type sarifLocation struct {
		PhysicalLocation sarifPhysLoc `json:"physicalLocation"`
	}
	type sarifResult struct {
		RuleID    string          `json:"ruleId"`
		Level     string          `json:"level"`
		Message   sarifMsg        `json:"message"`
		Locations []sarifLocation `json:"locations"`
	}
	type sarifDriver struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	type sarifTool struct {
		Driver sarifDriver `json:"driver"`
	}
	type sarifRun struct {
		Tool    sarifTool     `json:"tool"`
		Results []sarifResult `json:"results"`
	}
	type sarifLog struct {
		Version string     `json:"version"`
		Schema  string     `json:"$schema"`
		Runs    []sarifRun `json:"runs"`
	}

	results := make([]sarifResult, 0, len(findings))
	for _, f := range findings {
		results = append(results, sarifResult{
			RuleID:  f.RuleID,
			Level:   string(f.Severity),
			Message: sarifMsg{Text: fmt.Sprintf("[%s] %s", f.Resource, f.Message)},
			Locations: []sarifLocation{
				{
					PhysicalLocation: sarifPhysLoc{
						ArtifactLocation: sarifArtifact{URI: f.File},
						Region:           sarifRegion{StartLine: nonZero(f.Line, 1)},
					},
				},
			},
		})
	}

	doc := sarifLog{
		Version: "2.1.0",
		Schema:  "https://json.schemastore.org/sarif-2.1.0.json",
		Runs: []sarifRun{
			{
				Tool:    sarifTool{Driver: sarifDriver{Name: "celllint", Version: "2.0.0"}},
				Results: results,
			},
		},
	}
	return json.MarshalIndent(doc, "", "  ")
}

func isPinnedImage(img string) bool {
	if strings.Contains(img, "@sha256:") {
		parts := strings.SplitN(img, "@sha256:", 2)
		return len(parts[1]) >= 12
	}
	lastSlash := strings.LastIndex(img, "/")
	colon := strings.LastIndex(img, ":")
	if colon <= lastSlash {
		return false // untagged
	}
	tag := strings.TrimSpace(img[colon+1:])
	return tag != "" && !strings.EqualFold(tag, "latest")
}

func stripComment(line string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble {
				return line[:i]
			}
		}
	}
	return line
}

func splitKV(s string) (string, string, bool) {
	idx := strings.IndexByte(s, ':')
	if idx <= 0 {
		return "", "", false
	}
	return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+1:]), true
}

func trimQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func nonZero(a, fallback int) int {
	if a > 0 {
		return a
	}
	return fallback
}
