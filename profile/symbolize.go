package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ironpark/qngg"
)

// Symbolize rewrites a profile returned by qngg.Profile.Stop so that the
// Firefox Profiler shows function names: each "<wasm function N>" of a
// module described by mods (or of qjs, given Options.QJSSymbols) takes its
// symbol, and functions of compiled JavaScript are marked as JavaScript. Other
// fields are kept as they are.
func Symbolize(data []byte, mods []qngg.ProfileModule, opts Options) ([]byte, error) {
	var prof map[string]any

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	if err := dec.Decode(&prof); err != nil {
		return nil, fmt.Errorf("profile: decode: %w", err)
	}

	threads, ok := prof["threads"].([]any)
	if !ok {
		return nil, errors.New("profile: no threads")
	}

	// The typed view of the same document resolves the functions.
	var typed rawProfile
	if err := json.Unmarshal(data, &typed); err != nil {
		return nil, fmt.Errorf("profile: decode: %w", err)
	}

	r := newResolver(mods, opts)

	for ti, th := range threads {
		thread, ok := th.(map[string]any)
		if !ok || ti >= len(typed.Threads) {
			return nil, errors.New("profile: malformed thread")
		}

		if err := symbolizeThread(r, &typed.Threads[ti], thread); err != nil {
			return nil, err
		}
	}

	out, err := json.Marshal(prof)
	if err != nil {
		return nil, fmt.Errorf("profile: encode: %w", err)
	}

	return out, nil
}

func symbolizeThread(r *resolver, t *rawThread, thread map[string]any) error {
	funcs, err := r.threadFuncs(t)
	if err != nil {
		return err
	}

	funcTable, ok := thread["funcTable"].(map[string]any)
	if !ok {
		return errors.New("profile: malformed funcTable")
	}

	names, ok := funcTable["name"].([]any)
	if !ok || len(names) != len(funcs) {
		return errors.New("profile: malformed funcTable.name")
	}

	isJS, _ := funcTable["isJS"].([]any)
	relevant, _ := funcTable["relevantForJS"].([]any)

	strs := t.StringArray
	index := make(map[string]int, len(strs))

	for i, s := range strs {
		if _, dup := index[s]; !dup {
			index[s] = i
		}
	}

	for i := range funcs {
		name := funcs[i].name

		idx, ok := index[name]
		if !ok {
			idx = len(strs)
			strs = append(strs, name)
			index[name] = idx
		}

		names[i] = idx

		if funcs[i].jsFunc {
			if i < len(isJS) {
				isJS[i] = true
			}

			if i < len(relevant) {
				relevant[i] = true
			}
		}
	}

	thread["stringArray"] = strs

	return nil
}
