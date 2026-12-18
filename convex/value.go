package convex

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
)

// Int64 is a Convex int64 value. Plain Go integers encode as Convex numbers
// (float64); use Int64 when the function expects v.int64().
type Int64 int64

// Bytes is a Convex bytes value. A plain []byte in Args also encodes as
// bytes; use Bytes for struct fields so JSON marshaling keeps the type.
type Bytes []byte

// CommitTs is the placeholder for a mutation commit timestamp read back
// before it resolves to an Int64.
type CommitTs struct{}

func (CommitTs) String() string { return "[unresolved commit timestamp]" }

func (CommitTs) MarshalJSON() ([]byte, error) {
	return []byte(`{"$commitTs":null}`), nil
}

func (ts *CommitTs) UnmarshalJSON(raw []byte) error {
	var encoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return err
	}
	value, ok := encoded["$commitTs"]
	if !ok || len(encoded) != 1 || string(value) != "null" {
		return errors.New("malformed $commitTs field")
	}
	*ts = CommitTs{}
	return nil
}

func (value Int64) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"$integer": encodeInt64(int64(value))})
}

func (value *Int64) UnmarshalJSON(raw []byte) error {
	var encoded map[string]string
	if err := json.Unmarshal(raw, &encoded); err == nil {
		text, ok := encoded["$integer"]
		if !ok || len(encoded) != 1 {
			return errors.New("malformed $integer field")
		}
		decoded, err := decodeInt64(text)
		if err != nil {
			return err
		}
		*value = Int64(decoded)
		return nil
	}
	var plain int64
	if err := json.Unmarshal(raw, &plain); err != nil {
		return err
	}
	*value = Int64(plain)
	return nil
}

func (value Bytes) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{
		"$bytes": base64.StdEncoding.EncodeToString(value),
	})
}

func (value *Bytes) UnmarshalJSON(raw []byte) error {
	var encoded map[string]string
	if err := json.Unmarshal(raw, &encoded); err == nil {
		text, ok := encoded["$bytes"]
		if !ok || len(encoded) != 1 {
			return errors.New("malformed $bytes field")
		}
		decoded, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return err
		}
		*value = Bytes(decoded)
		return nil
	}
	var plain []byte
	if err := json.Unmarshal(raw, &plain); err != nil {
		return err
	}
	*value = Bytes(plain)
	return nil
}

func encodeInt64(value int64) string {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(value))
	return base64.StdEncoding.EncodeToString(buf[:])
}

func decodeInt64(text string) (int64, error) {
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, fmt.Errorf("received %d bytes, expected 8 for $integer", len(raw))
	}
	return int64(binary.LittleEndian.Uint64(raw)), nil
}

func encodeFloat(value float64) interface{} {
	if math.IsNaN(value) || math.IsInf(value, 0) || (value == 0 && math.Signbit(value)) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(value))
		return map[string]string{"$float": base64.StdEncoding.EncodeToString(buf[:])}
	}
	return value
}

const maxDepth = 128
const maxSafeInteger = 1 << 53

func encodeValue(value interface{}) (interface{}, error) {
	return encodeValueDepth(value, 0)
}

func encodeValueDepth(value interface{}, depth int) (interface{}, error) {
	if depth > maxDepth {
		return nil, errors.New("convex value nested too deeply")
	}
	switch typed := value.(type) {
	case nil, bool, string:
		return typed, nil
	case Int64:
		return map[string]string{"$integer": encodeInt64(int64(typed))}, nil
	case Bytes:
		return map[string]string{"$bytes": base64.StdEncoding.EncodeToString(typed)}, nil
	case []byte:
		return map[string]string{"$bytes": base64.StdEncoding.EncodeToString(typed)}, nil
	case CommitTs:
		return map[string]interface{}{"$commitTs": nil}, nil
	case float32:
		return encodeFloat(float64(typed)), nil
	case float64:
		return encodeFloat(typed), nil
	case int:
		return encodeInt(int64(typed))
	case int8:
		return encodeInt(int64(typed))
	case int16:
		return encodeInt(int64(typed))
	case int32:
		return encodeInt(int64(typed))
	case int64:
		return encodeInt(typed)
	case uint:
		return encodeUint(uint64(typed))
	case uint8:
		return encodeUint(uint64(typed))
	case uint16:
		return encodeUint(uint64(typed))
	case uint32:
		return encodeUint(uint64(typed))
	case uint64:
		return encodeUint(typed)
	case json.Number:
		number, err := typed.Float64()
		if err != nil {
			return nil, err
		}
		return encodeFloat(number), nil
	}

	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Pointer, reflect.Interface:
		if reflected.IsNil() {
			return nil, nil
		}
		return encodeValueDepth(reflected.Elem().Interface(), depth+1)
	case reflect.Map:
		if reflected.IsNil() {
			return nil, nil
		}
		if reflected.Type().Key().Kind() != reflect.String {
			return nil, fmt.Errorf("convex object keys must be strings, got %s", reflected.Type().Key())
		}
		// A single-key special object comes from a struct field of type
		// Int64, Bytes or CommitTs after JSON marshaling; validate and
		// pass it through canonically.
		if reflected.Len() == 1 {
			for _, key := range reflected.MapKeys() {
				switch key.String() {
				case "$integer", "$bytes", "$float", "$commitTs":
					decoded, err := decodeValueDepth(map[string]interface{}{
						key.String(): reflected.MapIndex(key).Interface(),
					}, depth+1)
					if err != nil {
						return nil, err
					}
					return encodeValueDepth(decoded, depth+1)
				}
			}
		}
		out := make(map[string]interface{}, reflected.Len())
		for _, key := range reflected.MapKeys() {
			if err := validateField(key.String()); err != nil {
				return nil, err
			}
			encoded, err := encodeValueDepth(reflected.MapIndex(key).Interface(), depth+1)
			if err != nil {
				return nil, err
			}
			out[key.String()] = encoded
		}
		return out, nil
	case reflect.Slice, reflect.Array:
		out := make([]interface{}, reflected.Len())
		for i := 0; i < reflected.Len(); i++ {
			encoded, err := encodeValueDepth(reflected.Index(i).Interface(), depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = encoded
		}
		return out, nil
	default:
		// Structs and other JSON-shaped values go through JSON so json tags
		// and MarshalJSON methods apply.
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var decoded interface{}
		// Decoding JSON just produced by Marshal cannot fail.
		_ = decoder.Decode(&decoded)
		return encodeValueDepth(decoded, depth+1)
	}
}

func encodeInt(value int64) (interface{}, error) {
	if value > maxSafeInteger || value < -maxSafeInteger {
		return nil, fmt.Errorf("integer %d exceeds the safe Convex number range; use convex.Int64", value)
	}
	return float64(value), nil
}

func encodeUint(value uint64) (interface{}, error) {
	if value > maxSafeInteger {
		return nil, fmt.Errorf("integer %d exceeds the safe Convex number range; use convex.Int64", value)
	}
	return float64(value), nil
}

func validateField(field string) error {
	if field == "" {
		return errors.New("convex field name must not be empty")
	}
	if len(field) > 1024 {
		return fmt.Errorf("field name exceeds maximum field name length 1024")
	}
	if field[0] == '$' {
		return fmt.Errorf("field name %q starts with a '$', which is reserved", field)
	}
	for i := 0; i < len(field); i++ {
		if field[i] < 32 || field[i] >= 127 {
			return fmt.Errorf("field name %q contains a non-ASCII or control character", field)
		}
	}
	return nil
}

func decodeRaw(raw json.RawMessage) (interface{}, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return decodeValueDepth(value, 0)
}

func decodeValueDepth(value interface{}, depth int) (interface{}, error) {
	if depth > maxDepth {
		return nil, errors.New("convex value nested too deeply")
	}
	switch typed := value.(type) {
	case nil, bool, string:
		return typed, nil
	case json.Number:
		return typed.Float64()
	case []interface{}:
		out := make([]interface{}, len(typed))
		for i, item := range typed {
			decoded, err := decodeValueDepth(item, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = decoded
		}
		return out, nil
	case map[string]interface{}:
		if len(typed) == 1 {
			for key, payload := range typed {
				switch key {
				case "$bytes":
					text, ok := payload.(string)
					if !ok {
						return nil, errors.New("malformed $bytes field")
					}
					decoded, err := base64.StdEncoding.DecodeString(text)
					if err != nil {
						return nil, err
					}
					return Bytes(decoded), nil
				case "$integer":
					text, ok := payload.(string)
					if !ok {
						return nil, errors.New("malformed $integer field")
					}
					decoded, err := decodeInt64(text)
					if err != nil {
						return nil, err
					}
					return Int64(decoded), nil
				case "$float":
					text, ok := payload.(string)
					if !ok {
						return nil, errors.New("malformed $float field")
					}
					raw, err := base64.StdEncoding.DecodeString(text)
					if err != nil {
						return nil, err
					}
					if len(raw) != 8 {
						return nil, fmt.Errorf("received %d bytes, expected 8 for $float", len(raw))
					}
					number := math.Float64frombits(binary.LittleEndian.Uint64(raw))
					if !(math.IsNaN(number) || math.IsInf(number, 0) || (number == 0 && math.Signbit(number))) {
						return nil, fmt.Errorf("float %v should be encoded as a number", number)
					}
					return number, nil
				case "$commitTs":
					if payload != nil {
						return nil, errors.New("malformed $commitTs field")
					}
					return CommitTs{}, nil
				case "$set", "$map":
					return nil, fmt.Errorf("received a %s which is no longer supported as a Convex type", key)
				}
			}
		}
		out := make(map[string]interface{}, len(typed))
		for field, item := range typed {
			if err := validateField(field); err != nil {
				return nil, err
			}
			decoded, err := decodeValueDepth(item, depth+1)
			if err != nil {
				return nil, err
			}
			out[field] = decoded
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unexpected convex value type %T", value)
	}
}
