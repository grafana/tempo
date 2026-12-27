package text

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Transformer related constants
const (
	// Pre-computed time conversion constants to avoid repeated calculations
	nanosPerSecond  = int64(time.Second)
	microsPerSecond = nanosPerSecond / 1000
	millisPerSecond = nanosPerSecond / 1000000

	// Thresholds for detecting unix timestamp units (10 seconds worth in each unit)
	unixTimeMinMilliseconds = 10 * nanosPerSecond
	unixTimeMinMicroseconds = 10 * nanosPerSecond * 1000
	unixTimeMinNanoSeconds  = 10 * nanosPerSecond * 1000000
)

// Transformer related variables
var (
	colorsNumberPositive = Colors{FgHiGreen}
	colorsNumberNegative = Colors{FgHiRed}
	colorsNumberZero     = Colors{}
	colorsURL            = Colors{Underline, FgBlue}
	rfc3339Milli         = "2006-01-02T15:04:05.000Z07:00"
	rfc3339Micro         = "2006-01-02T15:04:05.000000Z07:00"

	possibleTimeLayouts = []string{
		time.RFC3339,
		rfc3339Milli, // strfmt.DateTime.String()'s default layout
		rfc3339Micro,
		time.RFC3339Nano,
	}
)

// Transformer helps format the contents of an object to the user's liking.
type Transformer func(val interface{}) string

// NewNumberTransformer returns a number Transformer that:
//   - transforms the number as directed by 'format' (ex.: %.2f)
//   - colors negative values Red
//   - colors positive values Green
//
//gocyclo:ignore
func NewNumberTransformer(format string) Transformer {
	// Pre-compute negative format string to avoid repeated allocations; the
	// "-" takes the place of any sign that the format asks for
	negFormat := "-" + formatWithoutSignFlags(format)

	transformInt64 := func(val int64) string {
		if val < 0 {
			return colorsNumberNegative.Sprintf(negFormat, -uint64(val))
		}
		if val > 0 {
			return colorsNumberPositive.Sprintf(format, val)
		}
		return colorsNumberZero.Sprintf(format, val)
	}

	transformUint64 := func(val uint64) string {
		if val > 0 {
			return colorsNumberPositive.Sprintf(format, val)
		}
		return colorsNumberZero.Sprintf(format, val)
	}

	// Use type switch for O(1) type checking instead of sequential type assertions
	return func(val interface{}) string {
		switch v := val.(type) {
		case int:
			return transformInt64(int64(v))
		case int8:
			return transformInt64(int64(v))
		case int16:
			return transformInt64(int64(v))
		case int32:
			return transformInt64(int64(v))
		case int64:
			return transformInt64(v)
		case uint:
			return transformUint64(uint64(v))
		case uint8:
			return transformUint64(uint64(v))
		case uint16:
			return transformUint64(uint64(v))
		case uint32:
			return transformUint64(uint64(v))
		case uint64:
			return transformUint64(v)
		case float32:
			return transformFloat(v, format, negFormat)
		case float64:
			return transformFloat(v, format, negFormat)
		default:
			return fmt.Sprint(val)
		}
	}
}

// transformFloat formats a float in its original bit size, so that %g and %v
// use the shortest representation for T.
func transformFloat[T float32 | float64](val T, format, negFormat string) string {
	if val < 0 {
		// fmt writes +Inf with its sign even when the format does not ask
		// for one, so -Inf is formatted as is to avoid a "-+Inf"
		if math.IsInf(float64(val), -1) {
			return colorsNumberNegative.Sprintf(format, val)
		}
		return colorsNumberNegative.Sprintf(negFormat, -val)
	}
	if val > 0 {
		return colorsNumberPositive.Sprintf(format, val)
	}
	return colorsNumberZero.Sprintf(format, val)
}

// NewJSONTransformer returns a Transformer that can format a JSON string or an
// object into pretty-indented JSON-strings.
func NewJSONTransformer(prefix string, indent string) Transformer {
	return func(val interface{}) string {
		if valStr, ok := val.(string); ok {
			valStr = strings.TrimSpace(valStr)
			// Validate JSON before attempting to indent to avoid unnecessary processing
			if !json.Valid([]byte(valStr)) {
				return fmt.Sprintf("%#v", valStr)
			}
			var b bytes.Buffer
			if err := json.Indent(&b, []byte(valStr), prefix, indent); err == nil {
				return b.String()
			}
		} else if b, err := json.MarshalIndent(val, prefix, indent); err == nil {
			return string(b)
		}
		return fmt.Sprintf("%#v", val)
	}
}

// NewTimeTransformer returns a Transformer that can format a timestamp (a
// time.Time) into a well-defined time format defined using the provided layout
// (ex.: time.RFC3339).
//
// If a non-nil location value is provided, the time will be localized to that
// location (use time.Local to get localized timestamps).
func NewTimeTransformer(layout string, location *time.Location) Transformer {
	return func(val interface{}) string {
		// Check for time.Time first to avoid unnecessary fmt.Sprint conversion
		if valTime, ok := val.(time.Time); ok {
			return formatTime(valTime, layout, location)
		}
		// Only convert to string if not already time.Time
		rsp := fmt.Sprint(val)
		// Cycle through some supported layouts to see if the string form
		// of the object matches any of these layouts
		for _, possibleTimeLayout := range possibleTimeLayouts {
			if valTime, err := time.Parse(possibleTimeLayout, rsp); err == nil {
				return formatTime(valTime, layout, location)
			}
		}
		return rsp
	}
}

// NewUnixTimeTransformer returns a Transformer that can format a unix-timestamp
// into a well-defined time format as defined by 'layout'. This can handle
// unix-time in Seconds, MilliSeconds, Microseconds and Nanoseconds.
//
// The timestamp can be of any integer or float type, a json.Number, or a string
// with a decimal number; a fraction, as in 1289592855.25, is kept. Any other
// value, or one that is out of range, is printed as is.
//
// If a non-nil location value is provided, the time will be localized to that
// location (use time.Local to get localized timestamps).
func NewUnixTimeTransformer(layout string, location *time.Location) Transformer {
	transformer := NewTimeTransformer(layout, location)

	return func(val interface{}) string {
		if unixTime, fraction, ok := parseUnixTime(val); ok {
			return formatTimeUnix(unixTime, fraction, transformer)
		}
		return fmt.Sprint(val)
	}
}

// NewURLTransformer returns a Transformer that can format and pretty print a string
// that contains a URL (the text is underlined and colored Blue).
func NewURLTransformer(colors ...Color) Transformer {
	colorsToUse := colorsURL
	if len(colors) > 0 {
		colorsToUse = colors
	}

	return func(val interface{}) string {
		return colorsToUse.Sprint(val)
	}
}

// formatWithoutSignFlags returns the format with the flags that ask for a sign
// ("+" and " ") removed from all its verbs.
func formatWithoutSignFlags(format string) string {
	if !strings.ContainsAny(format, "+ ") {
		return format
	}

	var out strings.Builder
	for idx := 0; idx < len(format); idx++ {
		out.WriteByte(format[idx])
		if format[idx] != '%' {
			continue
		}
		// "%%" is a percent sign, and not the beginning of a verb
		if idx+1 < len(format) && format[idx+1] == '%' {
			idx++
			out.WriteByte(format[idx])
			continue
		}
		// the flags come right after the "%"
		for idx+1 < len(format) && strings.IndexByte("+-# 0", format[idx+1]) >= 0 {
			idx++
			if format[idx] != '+' && format[idx] != ' ' {
				out.WriteByte(format[idx])
			}
		}
	}
	return out.String()
}

func formatTime(t time.Time, layout string, location *time.Location) string {
	// the zero value and the epoch are what a time that was never set looks
	// like; any other time, before or after the epoch, is a value
	if t.IsZero() || t.Equal(time.Unix(0, 0)) {
		return ""
	}
	if location != nil {
		t = t.In(location)
	}
	return t.Format(layout)
}

// formatTimeUnix formats the timestamp made of a whole number and a fraction, as
// returned by parseUnixTime; both are in the unit that the magnitude implies.
func formatTimeUnix(unixTime int64, fraction int64, timeTransformer Transformer) string {
	// find the unit from the magnitude, so that a timestamp before the epoch
	// (a negative one) is read the same way as one after it
	magnitude := uint64(unixTime)
	if unixTime < 0 {
		magnitude = -magnitude
	}
	unitsPerSecond := int64(1)
	if magnitude >= uint64(unixTimeMinNanoSeconds) {
		unitsPerSecond = nanosPerSecond
	} else if magnitude >= uint64(unixTimeMinMicroseconds) {
		unitsPerSecond = microsPerSecond
	} else if magnitude >= uint64(unixTimeMinMilliseconds) {
		unitsPerSecond = millisPerSecond
	}
	// the remainder (like the fraction) is negative for a negative timestamp,
	// which time.Unix takes away from the seconds as it should
	seconds := unixTime / unitsPerSecond
	nanoseconds := (unixTime%unitsPerSecond)*(nanosPerSecond/unitsPerSecond) + fraction/unitsPerSecond
	return timeTransformer(time.Unix(seconds, nanoseconds))
}

// parseUnixTime returns the whole number in a timestamp, and the fraction after
// it in billionths; the fraction of a negative timestamp is negative. It fails
// for a value that is not a number, or does not fit in an int64.
//
//gocyclo:ignore
func parseUnixTime(val interface{}) (unixTime int64, fraction int64, ok bool) {
	switch v := val.(type) {
	case int:
		return int64(v), 0, true
	case int8:
		return int64(v), 0, true
	case int16:
		return int64(v), 0, true
	case int32:
		return int64(v), 0, true
	case int64:
		return v, 0, true
	case uint:
		return int64(v), 0, uint64(v) <= math.MaxInt64
	case uint8:
		return int64(v), 0, true
	case uint16:
		return int64(v), 0, true
	case uint32:
		return int64(v), 0, true
	case uint64:
		return int64(v), 0, v <= math.MaxInt64
	case float32:
		return parseUnixTimeFloat(float64(v), 32)
	case float64:
		return parseUnixTimeFloat(v, 64)
	case json.Number:
		if strings.ContainsAny(string(v), "eE") {
			if num, err := v.Float64(); err == nil {
				return parseUnixTimeFloat(num, 64)
			}
		}
		return parseUnixTimeString(string(v))
	case string:
		return parseUnixTimeString(v)
	}
	return 0, 0, false
}

// parseUnixTimeFloat goes through the shortest decimal form of the float, as
// its exact value has digits that were never in the timestamp: 1289592855.1 is
// 1289592855.099999904... in a float64.
func parseUnixTimeFloat(val float64, bitSize int) (int64, int64, bool) {
	return parseUnixTimeString(strconv.FormatFloat(val, 'f', -1, bitSize))
}

func parseUnixTimeString(val string) (int64, int64, bool) {
	whole, decimals := val, ""
	if idx := strings.IndexByte(val, '.'); idx >= 0 {
		whole, decimals = val[:idx], val[idx+1:]
		if decimals == "" || strings.Trim(decimals, "0123456789") != "" {
			return 0, 0, false
		}
	}
	unixTime, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, 0, false
	}

	fraction, digitValue := int64(0), nanosPerSecond/10
	for idx := 0; idx < len(decimals) && digitValue > 0; idx++ {
		fraction += int64(decimals[idx]-'0') * digitValue
		digitValue /= 10
	}
	if whole[0] == '-' { // and not unixTime < 0, which misses "-0.5"
		fraction = -fraction
	}
	return unixTime, fraction, true
}
