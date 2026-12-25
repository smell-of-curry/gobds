package gobds

import (
	"image/color"
	"reflect"

	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// Only packets beyond the original ordinary allowance pay this additional
// charge. Keep the actual decoded values for replay. Encoding a packet again
// for storage can lose conditional fields, and map frames can be partial.
//
// Budget for decoded protocol values by charging each referenced allocation
// (including shared values) plus space for allocator rounding. Reject
// unfamiliar shapes or deep data.
func decodedStorage(pk packet.Packet) int {
	b := storageBudget(maxPrefixBytes)
	b.visit(reflect.ValueOf(pk), 0)
	return maxPrefixBytes - int(b) + 16 // interface slot on a replay page
}

type storageBudget int

func (b *storageBudget) charge(n int) {
	*b -= storageBudget(n + n/4 + 16)
}

// visit counts storage outside the enclosing struct, slice or map.
// Protocol optionals are structs, including when their value is absent.
func (b *storageBudget) visit(v reflect.Value, depth int) {
	if *b < 0 {
		return
	}
	if depth > 64 {
		*b = -1
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			elem := v.Elem()
			b.charge(int(elem.Type().Size()))
			b.visit(elem, depth+1)
		}
	case reflect.String:
		if v.Len() != 0 {
			b.charge(v.Len())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			b.visit(v.Field(i), depth+1)
		}
	case reflect.Array, reflect.Slice:
		b.sequence(v, depth)
	case reflect.Map:
		b.mapping(v, depth)
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		*b = -1
	}
}

func (b *storageBudget) sequence(v reflect.Value, depth int) {
	elem := v.Type().Elem()
	if v.Kind() == reflect.Slice && v.Cap() != 0 {
		b.charge(int(elem.Size()) * v.Cap())
	}
	// Avoid walking individual skin bytes, chunk bytes or map pixels.
	if elem.Size() == 0 || elem.Kind() <= reflect.Complex128 || elem == reflect.TypeFor[color.RGBA]() {
		return
	}
	if v.Len() < v.Cap() {
		// Even elements past len may keep references alive.
		v = v.Slice(0, v.Cap())
	}
	for i := 0; i < v.Len() && *b >= 0; i++ {
		b.visit(v.Index(i), depth+1)
	}
}

func (b *storageBudget) mapping(v reflect.Value, depth int) {
	if v.IsNil() {
		return
	}
	// Allow a small initial bucket and spare capacity as a map grows.
	slot := int(v.Type().Key().Size()+v.Type().Elem().Size()) + 8
	b.charge(128 + 2*(v.Len()+8)*slot)
	iter := v.MapRange()
	for *b >= 0 && iter.Next() {
		b.visit(iter.Key(), depth+1)
		b.visit(iter.Value(), depth+1)
	}
}
