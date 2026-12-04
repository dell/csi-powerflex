// Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//      http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package preflight

import (
	"net"
	"regexp"
	"strings"
	"time"
)

// MigrationLogEntry represents a structured JSON log entry for migration events.
// FR-6.3: all migration-phase operations emit one entry per phase transition so
// that observability pipelines can parse the log stream without regex.
//
// These entries are written to stderr rather than the driver's csmlog stream
// intentionally: routing through csmlog would wrap each entry in csmlog's own
// JSON envelope, breaking pipeline parsers that expect bare JSON objects.
// Note: csmlog also writes to os.Stderr (see csmlog.go), so migration log
// entries share the stream with driver log lines. Consumers that parse
// migration entries must filter for lines that begin with '{' (JSON objects).
type MigrationLogEntry struct {
	MigrationPhase string `json:"migration_phase"`
	NodeName       string `json:"node_name"`
	PvName         string `json:"pv_name,omitempty"`
	Transport      string `json:"transport"`
	CheckName      string `json:"check_name"`
	CheckResult    string `json:"check_result"`
	Timestamp      string `json:"timestamp"`
}

// NewMigrationLogEntry creates a log entry with the current timestamp.
func NewMigrationLogEntry(phase, nodeName, pvName, transport, checkName, checkResult string) MigrationLogEntry {
	return MigrationLogEntry{
		MigrationPhase: phase,
		NodeName:       nodeName,
		PvName:         pvName,
		Transport:      transport,
		CheckName:      checkName,
		CheckResult:    checkResult,
		Timestamp:      time.Now().UTC().Format(time.RFC3339),
	}
}

// Sensitive data patterns to filter from log output.
var (
	// ipv4Pattern matches dotted-decimal IPv4 addresses optionally followed by :port.
	// \b word boundaries prevent matching inside longer digit sequences (e.g. "12.6.0.1extra")
	// but do NOT enforce that each octet is in the valid 0–255 range — strings such as
	// "999.999.999.999" will still match and be redacted. Over-redaction is intentional:
	// it is safer to redact a non-routable string than to leave a real IP address visible.
	// Version strings like "2.6.0.1" are protected by the versionPrefixWords check in
	// sanitizeIPv4, not by the regex itself.
	ipv4Pattern = regexp.MustCompile(`\b(\d{1,3}\.){3}\d{1,3}(:\d+)?\b`)

	// ipv6CandidateRe finds strings that may be IPv6 addresses. It intentionally
	// over-matches; sanitizeIPv6 validates each candidate with net.ParseIP, so
	// false positives like timestamps ("10:30:45") are never redacted.
	// Covers bare IPv6 (fd00::5), bracketed+port ([::1]:4420), and
	// link-local with zone (fe80::1%eth0).
	ipv6CandidateRe = regexp.MustCompile(`\[?[0-9a-fA-F]{0,4}(?::[0-9a-fA-F]{0,4}){2,7}(?:%[a-zA-Z0-9._-]+)?\]?(?::\d{1,5})?`)

	nqnPattern        = regexp.MustCompile(`nqn\.[^\s"']+`)
	credentialPattern = regexp.MustCompile(`(?i)(password|secret|token|credential|api[_-]?key)\s*[=:]\s*\S+`)
)

// SanitizeLogMessage removes sensitive data (IPv4, IPv6, NQNs, credentials) from log messages.
func SanitizeLogMessage(msg string) string {
	sanitized := sanitizeIPv4(msg)
	sanitized = sanitizeIPv6(sanitized)
	sanitized = nqnPattern.ReplaceAllString(sanitized, "[REDACTED-NQN]")
	sanitized = credentialPattern.ReplaceAllString(sanitized, "[REDACTED-CREDENTIAL]")
	return sanitized
}

// versionPrefixWords is the set of lower-case words that, when they appear as
// the token *immediately* before a dotted-decimal match, indicate that the
// match is a version string rather than an IP address (e.g. "version 2.6.0.1").
// Only the single word directly preceding the match is inspected — not the
// entire string — to prevent a "version" appearing earlier in a long message
// from accidentally exempting an unrelated IP address that follows later.
var versionPrefixWords = map[string]bool{
	"version":  true,
	"version:": true,
	"v":        true,
}

// lastWord returns the last whitespace-delimited token from s, lower-cased.
// Returns "" when s is empty or contains only whitespace.
func lastWord(s string) string {
	s = strings.TrimRight(s, " \t")
	idx := strings.LastIndexAny(s, " \t")
	if idx < 0 {
		return strings.ToLower(s)
	}
	return strings.ToLower(s[idx+1:])
}

// sanitizeIPv4 redacts IPv4 addresses while preserving dotted numeric versions
// that are immediately preceded by a version-introducing word such as "version",
// "version:", or "v" (for example, "version 2.6.0.1" or "v2.6.0.1").
//
// Only the single word directly before the match is examined. This prevents a
// "version" token appearing elsewhere in the same message from exempting an
// unrelated IP address that follows later in the string.
func sanitizeIPv4(msg string) string {
	matches := ipv4Pattern.FindAllStringIndex(msg, -1)
	if len(matches) == 0 {
		return msg
	}

	var sanitized strings.Builder
	sanitized.Grow(len(msg))
	last := 0
	for _, match := range matches {
		sanitized.WriteString(msg[last:match[0]])
		token := msg[match[0]:match[1]]
		preceding := lastWord(msg[last:match[0]])
		if versionPrefixWords[preceding] {
			sanitized.WriteString(token)
		} else {
			sanitized.WriteString("[REDACTED-IP]")
		}
		last = match[1]
	}
	sanitized.WriteString(msg[last:])
	return sanitized.String()
}

// sanitizeIPv6 redacts genuine IPv6 addresses while preserving timestamps and
// other colon-separated strings that do not parse as valid IPv6.
//
// Strategy: ipv6CandidateRe finds colon-hex token candidates (over-matching is
// intentional). For each candidate, the zone identifier and surrounding brackets
// are stripped, and net.ParseIP validates whether it is truly an IPv6 address.
// ip.To4() == nil confirms it is IPv6 rather than an IPv4-mapped form.
// Timestamps like "10:30:45" pass through net.ParseIP as nil and are preserved.
//
// Trailing-colon handling: Go network errors often look like
//
//	"dial fd00::5: connection refused"
//
// The candidate regex may consume "fd00::5:" (with the separator). After
// stripping brackets and zone identifiers, net.ParseIP("fd00::5:") returns nil
// and the address is left unredacted. We therefore strip a single trailing
// colon ONLY after the other stripping has completed, then re-append it to
// the replacement so the surrounding message remains valid.
func sanitizeIPv6(msg string) string {
	return ipv6CandidateRe.ReplaceAllStringFunc(msg, func(candidate string) string {
		addr := candidate
		// Strip surrounding brackets for [addr]:port form.
		if len(addr) > 0 && addr[0] == '[' {
			if end := strings.IndexByte(addr, ']'); end > 0 {
				addr = addr[1:end]
			}
		}
		// Strip optional zone identifier (e.g. %eth0).
		if idx := strings.IndexByte(addr, '%'); idx >= 0 {
			addr = addr[:idx]
		}
		// Strip a single trailing colon that may have been captured as a
		// field separator (e.g. "fd00::5:" from "dial fd00::5: refused").
		// Preserve it as a suffix so the surrounding message is not broken.
		trailingSuffix := ""
		if strings.HasSuffix(addr, ":") {
			addr = addr[:len(addr)-1]
			trailingSuffix = ":"
		}
		// net.ParseIP rejects non-IP strings like "10:30:45". Only genuine IPv6
		// addresses (not IPv4-mapped ones which would have a non-nil To4()) are
		// redacted.
		if ip := net.ParseIP(addr); ip != nil && ip.To4() == nil {
			return "[REDACTED-IP]" + trailingSuffix
		}
		return candidate
	})
}
