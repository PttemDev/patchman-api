package dbquery

import (
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Limits for the sampled field walk: deep or huge documents must not blow up
// the schema payload.
const (
	mongoFieldMaxDepth = 6
	mongoFieldMaxPaths = 400
	mongoFieldMaxElems = 20
)

// fieldAcc collects the paths and value types of sampled Mongo documents.
// Nested documents become dot paths; documents inside arrays add their keys
// under the array's path, the way Mongo's dot notation matches them.
type fieldAcc struct {
	order []string
	types map[string][]string // value types per path, first seen first
	elems map[string][]string // element types of array paths
	top   map[string]bool     // keys of the documents themselves
}

func newFieldAcc() *fieldAcc {
	return &fieldAcc{types: map[string][]string{}, elems: map[string][]string{}, top: map[string]bool{}}
}

func addType(list []string, t string) []string {
	for _, x := range list {
		if x == t {
			return list
		}
	}
	return append(list, t)
}

func (a *fieldAcc) see(path, t string) bool {
	if _, ok := a.types[path]; !ok {
		if len(a.order) >= mongoFieldMaxPaths {
			return false
		}
		a.order = append(a.order, path)
	}
	a.types[path] = addType(a.types[path], t)
	return true
}

func (a *fieldAcc) doc(prefix string, d bson.D, depth int) {
	for _, e := range d {
		p := e.Key
		if prefix != "" {
			p = prefix + "." + e.Key
		} else {
			a.top[p] = true
		}
		a.value(p, e.Value, depth)
	}
}

func (a *fieldAcc) value(path string, v any, depth int) {
	if !a.see(path, bsonTypeName(plainValue(v))) {
		return
	}
	switch x := v.(type) {
	case bson.D:
		if depth < mongoFieldMaxDepth {
			a.doc(path, x, depth+1)
		}
	case bson.A:
		for i, el := range x {
			if i >= mongoFieldMaxElems {
				break
			}
			a.elems[path] = addType(a.elems[path], bsonTypeName(plainValue(el)))
			if sub, ok := el.(bson.D); ok && depth < mongoFieldMaxDepth {
				a.doc(path, sub, depth+1)
			}
		}
	}
}

// typeOf joins the types seen for a path. null only counts when nothing
// else was seen; arrays name their element types: array<string>.
func (a *fieldAcc) typeOf(path string) string {
	var ts []string
	for _, t := range a.types[path] {
		if t == "array" {
			var es []string
			for _, e := range a.elems[path] {
				if e != "null" {
					es = append(es, e)
				}
			}
			if len(es) > 0 {
				t = "array<" + strings.Join(es, "|") + ">"
			}
		}
		if t != "null" {
			ts = append(ts, t)
		}
	}
	if len(ts) == 0 {
		return "null"
	}
	return strings.Join(ts, "|")
}

// result returns the top-level columns and every path, in first-seen order.
func (a *fieldAcc) result() (cols, fields []ColumnMeta) {
	cols, fields = []ColumnMeta{}, []ColumnMeta{}
	for _, p := range a.order {
		c := ColumnMeta{Name: p, Type: a.typeOf(p)}
		fields = append(fields, c)
		if a.top[p] {
			cols = append(cols, c)
		}
	}
	return cols, fields
}
