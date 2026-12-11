package convex

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	original := Args{
		"name":    "Ada",
		"count":   42,
		"ratio":   1.5,
		"enabled": true,
		"nothing": nil,
		"big":     Int64(-9223372036854775808),
		"blob":    []byte{1, 2, 3},
		"tags":    []string{"a", "b"},
		"nested":  map[string]interface{}{"inner": []interface{}{1, "two", false}},
		"nan":     math.NaN(),
		"inf":     math.Inf(1),
		"negZero": math.Copysign(0, -1),
	}
	encoded, err := encodeValue(original)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(encoded)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	doc := decoded.(map[string]interface{})
	if doc["name"] != "Ada" || doc["count"] != float64(42) || doc["enabled"] != true || doc["nothing"] != nil {
		t.Fatalf("decoded = %#v", doc)
	}
	if doc["big"] != Int64(-9223372036854775808) {
		t.Fatalf("big = %#v", doc["big"])
	}
	if !reflect.DeepEqual(doc["blob"], Bytes{1, 2, 3}) {
		t.Fatalf("blob = %#v", doc["blob"])
	}
	if !math.IsNaN(doc["nan"].(float64)) || !math.IsInf(doc["inf"].(float64), 1) {
		t.Fatalf("special floats = %#v %#v", doc["nan"], doc["inf"])
	}
	negZero := doc["negZero"].(float64)
	if negZero != 0 || !math.Signbit(negZero) {
		t.Fatalf("negZero = %v", negZero)
	}
}

func TestEncodeTypes(t *testing.T) {
	cases := []struct {
		value interface{}
		want  interface{}
	}{
		{int8(1), float64(1)},
		{int16(2), float64(2)},
		{int32(3), float64(3)},
		{int64(4), float64(4)},
		{uint(5), float64(5)},
		{uint8(6), float64(6)},
		{uint16(7), float64(7)},
		{uint32(8), float64(8)},
		{uint64(9), float64(9)},
		{float32(1.5), float64(1.5)},
		{json.Number("2.5"), float64(2.5)},
		{Bytes{9}, map[string]string{"$bytes": "CQ=="}},
		{CommitTs{}, map[string]interface{}{"$commitTs": nil}},
	}
	for _, tc := range cases {
		got, err := encodeValue(tc.value)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("encodeValue(%#v) = (%#v, %v), want %#v", tc.value, got, err, tc.want)
		}
	}

	type item struct {
		Name string `json:"name"`
		Big  Int64  `json:"big"`
		Blob Bytes  `json:"blob"`
	}
	encoded, err := encodeValue(Args{"item": item{Name: "x", Big: 7, Blob: Bytes{1}}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(encoded)
	if !strings.Contains(string(raw), "$integer") || !strings.Contains(string(raw), "$bytes") {
		t.Fatalf("struct encoding lost special types: %s", raw)
	}

	var pointer *int
	if got, err := encodeValue(pointer); err != nil || got != nil {
		t.Fatalf("nil pointer = (%#v, %v)", got, err)
	}
	number := 3
	if got, err := encodeValue(&number); err != nil || got != float64(3) {
		t.Fatalf("pointer = (%#v, %v)", got, err)
	}
	var nilMap map[string]interface{}
	if got, err := encodeValue(nilMap); err != nil || got != nil {
		t.Fatalf("nil map = (%#v, %v)", got, err)
	}
	if got, err := encodeValue(map[string]int{"a": 1}); err != nil ||
		!reflect.DeepEqual(got, map[string]interface{}{"a": float64(1)}) {
		t.Fatalf("typed map = (%#v, %v)", got, err)
	}
	if got, err := encodeValue([2]int{1, 2}); err != nil ||
		!reflect.DeepEqual(got, []interface{}{float64(1), float64(2)}) {
		t.Fatalf("array = (%#v, %v)", got, err)
	}
}

func TestEncodeErrors(t *testing.T) {
	deep := interface{}("leaf")
	for range maxDepth + 2 {
		deep = []interface{}{deep}
	}
	cases := []interface{}{
		int64(maxSafeInteger + 1),
		int64(-maxSafeInteger - 1),
		uint64(maxSafeInteger + 1),
		json.Number("not-a-number"),
		map[int]string{1: "x"},
		Args{"$reserved": 1},
		Args{"": 1},
		Args{strings.Repeat("a", 1025): 1},
		Args{"bad\x01field": 1},
		Args{"nested": Args{"$reserved": 1}},
		[]interface{}{Args{"$reserved": 1}},
		make(chan int),
		deep,
		map[string]interface{}{"$integer": "AA=="},
		map[string]interface{}{"$bytes": 123},
	}
	for _, value := range cases {
		if _, err := encodeValue(value); err == nil {
			t.Fatalf("encodeValue(%#v) expected error", value)
		}
	}
}

func TestDecodeErrors(t *testing.T) {
	cases := []string{
		`{"$bytes":123}`,
		`{"$bytes":"!!!"}`,
		`{"$integer":123}`,
		`{"$integer":"!!!"}`,
		`{"$integer":"AA=="}`,
		`{"$float":123}`,
		`{"$float":"!!!"}`,
		`{"$float":"AA=="}`,
		`{"$float":"AAAAAAAA+D8="}`, // 1.5, must be a plain number
		`{"$commitTs":123}`,
		`{"$set":[]}`,
		`{"$map":[]}`,
		`{"$reserved":1}`,
		`{"nested":{"$reserved":1}}`,
		`[{"$bytes":123}]`,
		`not json`,
	}
	for _, raw := range cases {
		if _, err := decodeRaw(json.RawMessage(raw)); err == nil {
			t.Fatalf("decodeRaw(%s) expected error", raw)
		}
	}
	deep := "1"
	for range maxDepth + 2 {
		deep = "[" + deep + "]"
	}
	if _, err := decodeRaw(json.RawMessage(deep)); err == nil {
		t.Fatal("deeply nested decode expected error")
	}
	if got, err := decodeRaw(nil); err != nil || got != nil {
		t.Fatalf("decodeRaw(nil) = (%#v, %v)", got, err)
	}
	if got, err := decodeValueDepth(struct{}{}, 0); err == nil || got != nil {
		t.Fatalf("decodeValueDepth(struct) = (%#v, %v)", got, err)
	}
	commitTs, err := decodeRaw(json.RawMessage(`{"$commitTs":null}`))
	if err != nil || commitTs != (CommitTs{}) {
		t.Fatalf("commitTs = (%#v, %v)", commitTs, err)
	}
	if (CommitTs{}).String() != "[unresolved commit timestamp]" {
		t.Fatal("CommitTs String mismatch")
	}
}

func TestSpecialTypeJSON(t *testing.T) {
	raw, err := json.Marshal(Int64(-1))
	if err != nil || string(raw) != `{"$integer":"//////////8="}` {
		t.Fatalf("Int64 marshal = (%s, %v)", raw, err)
	}
	var big Int64
	if err := json.Unmarshal(raw, &big); err != nil || big != -1 {
		t.Fatalf("Int64 unmarshal = (%d, %v)", big, err)
	}
	if err := json.Unmarshal([]byte(`42`), &big); err != nil || big != 42 {
		t.Fatalf("Int64 plain unmarshal = (%d, %v)", big, err)
	}
	for _, bad := range []string{`{"$other":"x"}`, `{"$integer":"AA=="}`, `"text"`} {
		if err := json.Unmarshal([]byte(bad), &big); err == nil {
			t.Fatalf("Int64 unmarshal %s expected error", bad)
		}
	}

	raw, err = json.Marshal(Bytes{1, 2})
	if err != nil || string(raw) != `{"$bytes":"AQI="}` {
		t.Fatalf("Bytes marshal = (%s, %v)", raw, err)
	}
	var blob Bytes
	if err := json.Unmarshal(raw, &blob); err != nil || !reflect.DeepEqual(blob, Bytes{1, 2}) {
		t.Fatalf("Bytes unmarshal = (%v, %v)", blob, err)
	}
	if err := json.Unmarshal([]byte(`"AQI="`), &blob); err != nil || !reflect.DeepEqual(blob, Bytes{1, 2}) {
		t.Fatalf("Bytes plain unmarshal = (%v, %v)", blob, err)
	}
	for _, bad := range []string{`{"$other":"x"}`, `{"$bytes":"!!!"}`, `123`} {
		if err := json.Unmarshal([]byte(bad), &blob); err == nil {
			t.Fatalf("Bytes unmarshal %s expected error", bad)
		}
	}

	raw, err = json.Marshal(CommitTs{})
	if err != nil || string(raw) != `{"$commitTs":null}` {
		t.Fatalf("CommitTs marshal = (%s, %v)", raw, err)
	}
	var ts CommitTs
	if err := json.Unmarshal(raw, &ts); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"$commitTs":1}`, `{"$other":null}`, `123`} {
		if err := json.Unmarshal([]byte(bad), &ts); err == nil {
			t.Fatalf("CommitTs unmarshal %s expected error", bad)
		}
	}
}

func TestDecodeIntoSpecialTypes(t *testing.T) {
	value, err := decodeRaw(json.RawMessage(
		`{"big":{"$integer":"CQAAAAAAAAA="},"blob":{"$bytes":"AQI="},"name":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Big  Int64  `json:"big"`
		Blob Bytes  `json:"blob"`
		Name string `json:"name"`
	}
	if err := decodeInto(value, &out); err != nil {
		t.Fatal(err)
	}
	if out.Big != 9 || !reflect.DeepEqual(out.Blob, Bytes{1, 2}) || out.Name != "x" {
		t.Fatalf("decodeInto = %+v", out)
	}
	if err := decodeInto(make(chan int), &out); err == nil {
		t.Fatal("decodeInto unmarshalable value expected error")
	}
}

type badMarshaler struct{}

func (badMarshaler) MarshalJSON() ([]byte, error) { return []byte("not json"), nil }

func TestEncodeBadMarshalerAndDecodeHugeNumber(t *testing.T) {
	if _, err := encodeValue(badMarshaler{}); err == nil {
		t.Fatal("bad marshaler expected error")
	}
	if _, err := decodeRaw(json.RawMessage(`1e999`)); err == nil {
		t.Fatal("huge number expected error")
	}
}
