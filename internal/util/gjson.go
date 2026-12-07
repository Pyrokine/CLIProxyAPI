package util

import (
	"strconv"
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"
)

// GJSONInt64 accepts exact JSON integers, including decimal and exponent notation and numeric strings.
func GJSONInt64(value gjson.Result) (int64, bool) {
	if value.Type != gjson.Number && value.Type != gjson.String {
		return 0, false
	}
	raw := value.Raw
	if value.Type == gjson.String {
		raw = strings.TrimSpace(value.Str)
	}
	if !gjson.Valid(raw) || gjson.Parse(raw).Type != gjson.Number {
		return 0, false
	}
	sign := ""
	if strings.HasPrefix(raw, "-") {
		sign, raw = "-", raw[1:]
	}
	mantissa, exponent := raw, "0"
	if index := strings.IndexAny(raw, "eE"); index >= 0 {
		mantissa, exponent = raw[:index], raw[index+1:]
	}
	fraction := 0
	if index := strings.IndexByte(mantissa, '.'); index >= 0 {
		fraction = len(mantissa) - index - 1
		mantissa = mantissa[:index] + mantissa[index+1:]
	}
	digits := strings.TrimLeft(mantissa, "0")
	if digits == "" {
		return 0, true
	}
	power, err := strconv.ParseInt(exponent, 10, 64)
	if err != nil || power > int64(fraction)+19 || power < -int64(len(digits)) {
		return 0, false
	}
	shift := power - int64(fraction)
	if shift < 0 {
		remove := -shift
		if remove >= int64(len(digits)) || strings.Trim(digits[len(digits)-int(remove):], "0") != "" {
			return 0, false
		}
		digits = digits[:len(digits)-int(remove)]
	} else {
		if int64(len(digits))+shift > 19 {
			return 0, false
		}
		digits += strings.Repeat("0", int(shift))
	}
	integer, err := strconv.ParseInt(sign+digits, 10, 64)
	return integer, err == nil
}

// GetGJSONBytesNoCopy returns a GJSON result that may reference data directly.
// Callers must not retain the result or mutate data while using it.
func GetGJSONBytesNoCopy(data []byte, path string) gjson.Result {
	if len(data) == 0 {
		return gjson.Result{}
	}
	return gjson.Get(unsafe.String(unsafe.SliceData(data), len(data)), path)
}

// ParseGJSONBytesNoCopy parses data into a GJSON result that references data
// directly. gjson.ParseBytes copies the whole document, which is prohibitive
// for multi-megabyte payloads. Callers must not retain the result or mutate
// data while using it.
func ParseGJSONBytesNoCopy(data []byte) gjson.Result {
	if len(data) == 0 {
		return gjson.Result{}
	}
	return gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data)))
}
