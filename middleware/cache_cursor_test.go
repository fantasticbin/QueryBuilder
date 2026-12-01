package middleware

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestTypedCursorValuesRoundTrip(t *testing.T) {
	t.Parallel()

	stamp := time.Date(2026, 8, 13, 15, 4, 5, 0, time.UTC)
	original := typedCursorValues{
		nil,
		true,
		"id-1",
		1,
		int8(2),
		int16(3),
		int32(4),
		int64(5),
		uint(6),
		uint8(7),
		uint16(8),
		uint32(9),
		uint64(10),
		float32(1.5),
		float64(2.5),
		json.Number("3.10"),
		stamp,
		[]byte("ab"),
	}

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal typed cursor values: %v", err)
	}

	var restored typedCursorValues
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatalf("unmarshal typed cursor values: %v", err)
	}
	if len(restored) != len(original) {
		t.Fatalf("expected %d values, got %d", len(original), len(restored))
	}
	for i := range original {
		if !cursorValueEqual(original[i], restored[i]) {
			t.Fatalf("index %d: original %T(%[2]v) restored %T(%[3]v)", i, original[i], restored[i])
		}
	}
}

func TestTypedCursorValuesLegacyIntegerBecomesInt64(t *testing.T) {
	t.Parallel()

	var restored typedCursorValues
	if err := json.Unmarshal([]byte(`[12, 3.5, "x"]`), &restored); err != nil {
		t.Fatalf("unmarshal legacy cursor values: %v", err)
	}
	if len(restored) != 3 {
		t.Fatalf("expected 3 values, got %#v", restored)
	}
	if _, ok := restored[0].(int64); !ok || restored[0].(int64) != 12 {
		t.Fatalf("expected int64(12), got %T %[1]v", restored[0])
	}
	if _, ok := restored[1].(float64); !ok || restored[1].(float64) != 3.5 {
		t.Fatalf("expected float64(3.5), got %T %[1]v", restored[1])
	}
	if restored[2] != "x" {
		t.Fatalf("expected string x, got %#v", restored[2])
	}
}

func cursorValueEqual(left any, right any) bool {
	leftTime, leftIsTime := left.(time.Time)
	rightTime, rightIsTime := right.(time.Time)
	if leftIsTime || rightIsTime {
		return leftIsTime && rightIsTime && leftTime.Equal(rightTime)
	}
	return reflect.DeepEqual(left, right)
}

func TestTypedCursorValuesBSONRoundTrip(t *testing.T) {
	t.Parallel()

	oid := bson.NewObjectID()
	dt := bson.NewDateTimeFromTime(time.Date(2026, 11, 24, 10, 20, 30, 123000000, time.UTC))
	dec, err := bson.ParseDecimal128("12345.6789")
	if err != nil {
		t.Fatalf("parse decimal128: %v", err)
	}
	ts := bson.Timestamp{T: 1700000000, I: 7}
	bin := bson.Binary{Subtype: 4, Data: []byte{1, 2, 3, 4}}
	sym := bson.Symbol("sym-1")

	original := typedCursorValues{oid, dt, dec, ts, bin, sym}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal bson cursor values: %v", err)
	}

	var restored typedCursorValues
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatalf("unmarshal bson cursor values: %v", err)
	}
	if len(restored) != len(original) {
		t.Fatalf("expected %d values, got %d", len(original), len(restored))
	}
	if got, ok := restored[0].(bson.ObjectID); !ok || got != oid {
		t.Fatalf("expected bson.ObjectID(%v), got %T(%v)", oid, restored[0], restored[0])
	}
	if got, ok := restored[1].(bson.DateTime); !ok || got != dt {
		t.Fatalf("expected bson.DateTime(%v), got %T(%v)", dt, restored[1], restored[1])
	}
	if got, ok := restored[2].(bson.Decimal128); !ok || got.String() != dec.String() {
		t.Fatalf("expected bson.Decimal128(%v), got %T(%v)", dec, restored[2], restored[2])
	}
	if got, ok := restored[3].(bson.Timestamp); !ok || got != ts {
		t.Fatalf("expected bson.Timestamp(%v), got %T(%v)", ts, restored[3], restored[3])
	}
	if got, ok := restored[4].(bson.Binary); !ok || !reflect.DeepEqual(got, bin) {
		t.Fatalf("expected bson.Binary(%v), got %T(%v)", bin, restored[4], restored[4])
	}
	if got, ok := restored[5].(bson.Symbol); !ok || got != sym {
		t.Fatalf("expected bson.Symbol(%v), got %T(%v)", sym, restored[5], restored[5])
	}
}
