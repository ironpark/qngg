package qngg

import "context"

// arrayFrom returns Array.from(v), such as the entries of a Map or the
// values of a Set.
func (r *Runtime) arrayFrom(v *Value) (*Value, error) {
	array, err := r.global.Get("Array")
	if err != nil {
		return nil, err
	}
	defer array.Free()

	return array.Invoke(context.Background(), "from", v)
}

// entries calls fn with each key and value of a Map, or with each own
// property of another object (see forEach), until fn returns an error. Both
// values are only valid during the call.
func (v *Value) entries(fn func(key, value *Value) error) error {
	if !v.IsMap() {
		return v.forEach(fn)
	}

	pairs, err := v.rt.arrayFrom(v)
	if err != nil {
		return err
	}
	defer pairs.Free()

	return pairs.items(func(_ int, pair *Value) error {
		var key *Value

		return pair.items(func(i int, item *Value) error {
			if i == 0 {
				key = item

				return nil
			}

			return fn(key, item)
		})
	})
}
