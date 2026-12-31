// Package jsontime parses RFC 3339 timestamps and Unix epoch values from JSON
// payloads returned by provider quota and authentication APIs.
package jsontime

import (
	"encoding/json"
	"time"
)

// ParseTime returns an RFC 3339 timestamp in UTC, or nil for invalid input.
func ParseTime(value string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil
	}
	return new(t.UTC())
}

// UnixSeconds returns a positive Unix timestamp in the JSON date range.
func UnixSeconds(value int64) *time.Time {
	if value <= 0 || value >= 253402300800 {
		return nil
	}
	return new(time.Unix(value, 0).UTC())
}

// UnixMillis returns a positive millisecond timestamp in the JSON date range.
func UnixMillis(value int64) *time.Time {
	if value <= 0 || value >= 253402300800000 {
		return nil
	}
	return new(time.UnixMilli(value).UTC())
}

// OptionalTime accepts RFC 3339 strings and Unix epochs in seconds or milliseconds.
func OptionalTime(raw json.RawMessage) *time.Time {
	var date string
	if json.Unmarshal(raw, &date) == nil {
		return ParseTime(date)
	}
	var epoch int64
	if json.Unmarshal(raw, &epoch) != nil {
		return nil
	}
	if epoch >= 100_000_000_000 {
		return UnixMillis(epoch)
	}
	return UnixSeconds(epoch)
}
