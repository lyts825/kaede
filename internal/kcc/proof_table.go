package kcc

// Branches usually have only a few live objects. Store them contiguously
// and add an index for larger scopes. Values are read by copy, just as for
// a map. Nested slices in contents remain immutable across branches.
type proofEntry[K comparable, V any] struct {
	key K
	val V
}

type proofTable[K comparable, V any] struct {
	items  []proofEntry[K, V]
	index  map[K]int // one-based position, zero for a missing key
	shared bool
}

func (t *proofTable[K, V]) find(key K) int {
	if t.index != nil {
		return t.index[key] - 1
	}
	for i := len(t.items) - 1; i >= 0; i-- {
		if t.items[i].key == key {
			return i
		}
	}
	return -1
}

func (t *proofTable[K, V]) lookup(key K) (V, bool) {
	if i := t.find(key); i >= 0 {
		return t.items[i].val, true
	}
	var zero V
	return zero, false
}

func (t *proofTable[K, V]) get(key K) V {
	v, _ := t.lookup(key)
	return v
}

func (t *proofTable[K, V]) reindex() {
	t.index = make(map[K]int, len(t.items))
	for j := range t.items {
		t.index[t.items[j].key] = j + 1
	}
}

// Both successors share the old storage until their first change. Never
// expose a mutable pointer to an entry, even if the table is unshared.
func (t *proofTable[K, V]) detach(extra int) {
	n := len(t.items)
	buf := make([]proofEntry[K, V], n, max(2, n+extra))
	copy(buf, t.items)
	t.items, t.index, t.shared = buf, nil, false
	if n > 8 {
		t.reindex()
	}
}

func (t *proofTable[K, V]) set(key K, v V) {
	i := t.find(key)
	if t.shared {
		extra := 0
		if i < 0 {
			extra = 1
		}
		t.detach(extra)
	}
	if i >= 0 {
		t.items[i].val = v
		return
	}
	t.items = append(t.items, proofEntry[K, V]{key, v})
	if t.index != nil {
		t.index[key] = len(t.items)
	} else if len(t.items) > 8 {
		t.reindex()
	}
}

func (t *proofTable[K, V]) remove(key K) {
	i := t.find(key)
	if i < 0 {
		return
	}
	last := len(t.items) - 1
	if t.shared {
		if last == 0 {
			*t = proofTable[K, V]{}
			return
		}
		t.detach(0)
	}
	t.items[i] = t.items[last]
	if t.index != nil {
		t.index[t.items[i].key] = i + 1
		delete(t.index, key)
	}
	t.items[last] = proofEntry[K, V]{}
	t.items = t.items[:last]
}
