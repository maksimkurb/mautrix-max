package maxgo

import (
	"strconv"
)

// Helpers for reading loosely typed payloads. All of them return a zero value for a missing or unexpected type.

func toInt(v any) int64 {
	switch val := v.(type) {
	case *MaxExtValue:
		if val != nil {
			return val.Value
		}
	case int64:
		return val
	case int:
		return int64(val)
	case int8:
		return int64(val)
	case int16:
		return int64(val)
	case int32:
		return int64(val)
	case uint8:
		return int64(val)
	case uint16:
		return int64(val)
	case uint32:
		return int64(val)
	case uint64:
		return int64(val)
	case float32:
		return int64(val)
	case float64:
		return int64(val)
	case string:
		n, _ := strconv.ParseInt(val, 10, 64)
		return n
	}
	return 0
}

func toFloat(v any) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case float32:
		return float64(val)
	default:
		return float64(toInt(v))
	}
}

func toStr(v any) string {
	s, _ := v.(string)
	return s
}

func toMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func toList(v any) []any {
	l, _ := v.([]any)
	return l
}

func firstStr(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s := toStr(m[key]); s != "" {
			return s
		}
	}
	return ""
}
