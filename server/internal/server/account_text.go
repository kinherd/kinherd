// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
)

// Plain-words helpers for the account pages: a browser's User-Agent and the activity log's event slugs, shown as
// sentences a person can read.

// browserName turns a User-Agent into "Chrome on macOS"; unknown parts are left out.
func browserName(ua string) string {
	br := ""
	switch {
	case strings.Contains(ua, "Edg/") || strings.Contains(ua, "EdgA/"):
		br = "Edge"
	case strings.Contains(ua, "OPR/") || strings.Contains(ua, "Opera"):
		br = "Opera"
	case strings.Contains(ua, "Firefox/") || strings.Contains(ua, "FxiOS/"):
		br = "Firefox"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/"):
		br = "Chrome"
	case strings.Contains(ua, "Safari/"):
		br = "Safari"
	}
	os := ""
	switch {
	case strings.Contains(ua, "Android"):
		os = "Android"
	case strings.Contains(ua, "iPhone"):
		os = "iPhone"
	case strings.Contains(ua, "iPad"):
		os = "iPad"
	case strings.Contains(ua, "Windows"):
		os = "Windows"
	case strings.Contains(ua, "Mac OS X") || strings.Contains(ua, "Macintosh"):
		os = "macOS"
	case strings.Contains(ua, "CrOS"):
		os = "ChromeOS"
	case strings.Contains(ua, "Linux"):
		os = "Linux"
	}
	switch {
	case br != "" && os != "":
		return br + " on " + os
	case br != "":
		return br
	case os != "":
		return os
	}
	return "Unknown browser"
}

// eventText is one activity-log row as a sentence. detail is the logged detail (a name, an id or a note).
func eventText(event, detail string) string {
	d := strings.TrimSpace(detail)
	with := func(base, sep string) string {
		if d == "" {
			return base
		}
		return base + sep + d
	}
	switch event {
	case "registered":
		return "Account created"
	case "sign-in":
		if strings.HasPrefix(d, "recovery code") {
			return "Signed in with a recovery code"
		}
		return "Signed in with a passkey"
	case "sign-in-failed", "recovery-failed", "register-failed":
		return "A sign-in attempt failed"
	case "sign-in-refused":
		return "A sign-in was refused for safety"
	case "sign-out":
		return "Signed out"
	case "sessions-revoked":
		return "Signed out other browsers"
	case "reauth":
		return "Confirmed with a passkey"
	case "reauth-failed":
		return "A passkey confirmation failed"
	case "passkey-added", "passkey-enrolled":
		return with("Added a passkey", ": ")
	case "passkey-removed":
		return "Removed a passkey"
	case "recovery-codes-regenerated":
		return "Made new recovery codes"
	case "key-created":
		return with("Created key", " ")
	case "key-revoked":
		return "Revoked a key"
	case "key-reach":
		return "Changed which devices a key may use"
	case "key-limit":
		return "Changed what a key may spend"
	case "device-approved":
		return with("Approved device", " ")
	case "device-denied":
		return with("Declined device", " ")
	case "pairing-code-created":
		return "Made a pairing code"
	case "pairing-code-cancelled":
		return "Cancelled a pairing code"
	case "credits-shared":
		return with("Shared", " ")
	case "credits-unshared":
		return with("Stopped sharing", " ")
	case "credits-stopped":
		return "Stopped offering all devices"
	case "credits-reported":
		return "Reported a use"
	case "credits-price":
		return with("Changed the price of", " ")
	case "group-created":
		return "Created a group"
	case "group-deleted":
		return "Deleted a group"
	case "group-invited":
		d = strings.TrimSpace(strings.TrimLeft(d, "0123456789")) // the log keeps "<group id> <handle>"
		return with("Invited", " ")
	case "group-member-removed":
		return "Removed a group member"
	case "group-shared":
		return "Shared a device with a group"
	case "group-unshared":
		return "Stopped sharing a device with a group"
	case "group-joined":
		return "Joined a group"
	case "group-left":
		return "Left or declined a group"
	case "exported", "account-exported":
		return "Downloaded the account data"
	case "limits-changed":
		return "Account limits changed"
	}
	if strings.HasPrefix(event, "account-") {
		return "Account " + strings.ReplaceAll(strings.TrimPrefix(event, "account-"), "-", " ")
	}
	s := strings.ReplaceAll(event, "-", " ")
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
