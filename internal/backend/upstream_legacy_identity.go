package backend

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// The "official" mode gave every upstream this one identity, so unrelated
// installations appeared upstream as the same device.
const (
	legacyOfficialUserAgent     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Emby/1.0.0"
	legacyOfficialClient        = "Emby Web"
	legacyOfficialClientVersion = "4.8.3.0"
	legacyOfficialDeviceName    = "Chrome Windows"
	legacyOfficialDeviceID      = "official-spoof-id"
)

// The identity that replaces it, as sent by the real Hills client for Windows.
const (
	hillsUserAgent     = "Hills Windows/1.7.3 (windows; 26100.ge_release.240331-1435)"
	hillsClient        = "Hills Windows"
	hillsClientVersion = "1.7.3"
)

// migrateLegacyOfficialIdentity turns the removed "official" mode into "custom"
// and replaces its shared identity, including where an earlier version already
// saved it as "custom". Once an administrator changed any other field, only the
// shared device ID is replaced and the rest is kept.
func migrateLegacyOfficialIdentity(upstream *UpstreamConfig, serverID string) {
	if upstream.SpoofClient == "official" {
		upstream.SpoofClient = "custom"
		for _, field := range []struct {
			value    *string
			fallback string
		}{
			{&upstream.CustomUserAgent, legacyOfficialUserAgent},
			{&upstream.CustomClient, legacyOfficialClient},
			{&upstream.CustomClientVersion, legacyOfficialClientVersion},
			{&upstream.CustomDeviceName, legacyOfficialDeviceName},
			{&upstream.CustomDeviceId, legacyOfficialDeviceID},
		} {
			if *field.value == "" {
				*field.value = field.fallback
			}
		}
	}
	if upstream.CustomDeviceId != legacyOfficialDeviceID {
		return
	}
	if upstream.CustomUserAgent == legacyOfficialUserAgent && upstream.CustomClient == legacyOfficialClient &&
		upstream.CustomClientVersion == legacyOfficialClientVersion && upstream.CustomDeviceName == legacyOfficialDeviceName {
		upstream.CustomUserAgent = hillsUserAgent
		upstream.CustomClient = hillsClient
		upstream.CustomClientVersion = hillsClientVersion
		upstream.CustomDeviceName = derivedDeviceName(serverID, upstream.ID)
	}
	upstream.CustomDeviceId = derivedDeviceID(serverID, upstream.ID)
}

// Both derived values depend only on IDs that are random and persisted per
// installation, so they stay the same across restarts even when the
// configuration file cannot be rewritten.
func derivedDeviceID(serverID, upstreamID string) string {
	sum := sha256.Sum256([]byte("eio-device-id-v1\x00" + serverID + "\x00" + upstreamID))
	return hex.EncodeToString(sum[:16])
}

// derivedDeviceName has the form Windows gives a new computer: DESKTOP- and
// seven upper-case letters or digits.
func derivedDeviceName(serverID, upstreamID string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	sum := sha256.Sum256([]byte("eio-device-name-v1\x00" + serverID + "\x00" + upstreamID))
	var name strings.Builder
	name.WriteString("DESKTOP-")
	for _, b := range sum[:7] {
		name.WriteByte(alphabet[int(b)%len(alphabet)])
	}
	return name.String()
}
