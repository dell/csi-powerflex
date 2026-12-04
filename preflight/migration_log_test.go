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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationLogEntry_ContainsRequiredFields(t *testing.T) {
	entry := NewMigrationLogEntry("preflight", "worker-01", "", "nvmetcp", "kernel-modules", "pass")

	data, err := json.Marshal(entry)
	require.NoError(t, err)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &parsed))

	assert.Equal(t, "preflight", parsed["migration_phase"])
	assert.Equal(t, "worker-01", parsed["node_name"])
	assert.Equal(t, "nvmetcp", parsed["transport"])
	assert.Equal(t, "kernel-modules", parsed["check_name"])
	assert.Equal(t, "pass", parsed["check_result"])
	assert.NotEmpty(t, parsed["timestamp"])
}

func TestMigrationLogEntry_ExcludesSensitiveData(t *testing.T) {
	entry := NewMigrationLogEntry("preflight", "worker-01", "", "nvmetcp", "kernel-modules", "pass")
	data, err := json.Marshal(entry)
	require.NoError(t, err)
	raw := string(data)

	assert.NotContains(t, raw, "10.0.0.1")
	assert.NotContains(t, raw, "nqn.")
	assert.NotContains(t, raw, "password")
}

func TestSanitizeLogMessage_RemovesIPs(t *testing.T) {
	msg := "Failed to connect to array at 10.0.200.5:443 with target nqn.2014-08.com.dell"
	sanitized := SanitizeLogMessage(msg)

	assert.NotContains(t, sanitized, "10.0.200.5")
	assert.NotContains(t, sanitized, "nqn.2014")
	assert.Contains(t, sanitized, "[REDACTED-IP]")
	assert.Contains(t, sanitized, "[REDACTED-NQN]")
}

func TestSanitizeLogMessage_RemovesIPv6AndPreservesVersions(t *testing.T) {
	msg := "connect to [2001:db8::10]:4420 via fe80::1%eth0; nvme version 2.6.0.1"
	sanitized := SanitizeLogMessage(msg)

	assert.NotContains(t, sanitized, "2001:db8::10")
	assert.NotContains(t, sanitized, "fe80::1")
	assert.Contains(t, sanitized, "nvme version 2.6.0.1")
}

func TestSanitizeLogMessage_RemovesCredentials(t *testing.T) {
	msg := "Authenticating with password=secretpass123 and user=admin"
	sanitized := SanitizeLogMessage(msg)

	assert.NotContains(t, sanitized, "secretpass123")
}

func TestSanitizeLogMessage_PreservesCleanMessages(t *testing.T) {
	msg := "Preflight check completed successfully on node worker-01"
	sanitized := SanitizeLogMessage(msg)

	assert.Equal(t, msg, sanitized)
}

func TestSanitizeLogMessage_IPv6NoPseudoRedaction(t *testing.T) {
	// Timestamps must NOT be redacted.
	msg := "job started at 10:30:45 on 2026-11-24T10:30:45Z"
	sanitized := SanitizeLogMessage(msg)
	assert.Equal(t, msg, sanitized, "timestamps must not be redacted as IPv6")
}

func TestSanitizeLogMessage_IPv6FullyRedacted(t *testing.T) {
	cases := []struct {
		input    string
		contains string // fragment that MUST NOT appear in output
	}{
		{"target fd00::5 unreachable", "fd00::5"},
		{"connect [2001:db8::1]:4420", "2001:db8::1"},
		{"src fe80::1%eth0 dst", "fe80::1"},
		{"loopback ::1 addr", "::1"},
	}
	for _, tc := range cases {
		sanitized := SanitizeLogMessage(tc.input)
		assert.NotContains(t, sanitized, tc.contains, "IPv6 address must be fully redacted: %s", tc.input)
		assert.Contains(t, sanitized, "[REDACTED-IP]", "redacted marker expected: %s", tc.input)
	}
}

func TestNewMigrationLogEntry_TimestampNotEmpty(t *testing.T) {
	entry := NewMigrationLogEntry("cutover", "node-1", "", "sdc", "switchover", "started")
	assert.NotEmpty(t, entry.Timestamp)
}

func TestSanitizeLogMessage_PreservesVersionStrings(t *testing.T) {
	// Version strings like "2.6.0.1" embedded in a sentence must NOT be redacted
	// as IPv4 addresses. The sanitizer prefix-checks for "version"/"v" before
	// the dot-quad token to distinguish versions from real IPs.
	cases := []struct {
		input    string
		mustKeep string
	}{
		{"nvme-cli version 2.6.0.1 build info", "2.6.0.1"},
		{"nvme-cli v2.6.0.1 info", "2.6.0.1"},
		{"nvme version: 2.6.0.1", "2.6.0.1"},
	}
	for _, tc := range cases {
		sanitized := SanitizeLogMessage(tc.input)
		assert.Contains(t, sanitized, tc.mustKeep,
			"version string must not be redacted: %s", tc.input)
	}
}
