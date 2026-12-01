package dbquery

import (
	"strconv"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestFieldAccNestedPathsAndTypes(t *testing.T) {
	a := newFieldAcc()
	a.doc("", bson.D{
		{Key: "_id", Value: bson.NewObjectID()},
		{Key: "code", Value: int32(5)},
		{Key: "createdAt", Value: bson.NewDateTimeFromTime(time.Now())},
		{Key: "amount", Value: bson.NewDecimal128(1, 2)},
		{Key: "note", Value: nil},
		{Key: "address", Value: bson.D{{Key: "city", Value: "Ankara"}, {Key: "geo", Value: bson.D{{Key: "lat", Value: 39.9}}}}},
		{Key: "items", Value: bson.A{bson.D{{Key: "sku", Value: "a1"}, {Key: "qty", Value: int64(2)}}}},
		{Key: "tags", Value: bson.A{"x", "y"}},
		{Key: "a.b", Value: "dotted key"},
	}, 0)
	a.doc("", bson.D{{Key: "code", Value: "A5"}, {Key: "note", Value: "hi"}}, 0)

	cols, fields := a.result()
	got := map[string]string{}
	for _, f := range fields {
		got[f.Name] = f.Type
	}
	want := map[string]string{
		"_id": "objectId", "code": "int|string", "createdAt": "date", "amount": "decimal", "note": "string",
		"address": "object", "address.city": "string", "address.geo.lat": "double",
		"items": "array<object>", "items.sku": "string", "items.qty": "long", "tags": "array<string>",
		"a.b": "string",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: got %q want %q", k, got[k], w)
		}
	}
	top := map[string]bool{}
	for _, c := range cols {
		top[c.Name] = true
	}
	if !top["a.b"] || !top["address"] || top["address.city"] || top["items.sku"] {
		t.Errorf("top-level columns wrong: %v", cols)
	}
}

func TestFieldAccCapsPaths(t *testing.T) {
	a := newFieldAcc()
	d := bson.D{}
	for i := 0; i < mongoFieldMaxPaths+50; i++ {
		d = append(d, bson.E{Key: "k" + strconv.Itoa(i), Value: 1})
	}
	a.doc("", d, 0)
	if _, f := a.result(); len(f) != mongoFieldMaxPaths {
		t.Fatalf("paths = %d", len(f))
	}
}
