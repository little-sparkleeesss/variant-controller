package mutate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Operation 是 RFC 6902 JSON Patch 操作。
type Operation struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value,omitempty"`
}

// JSONPatch 对比两个对象并生成 JSON Patch（RFC 6902）。
func JSONPatch(original, modified any) ([]byte, error) {
	a, err := toJSONValue(original)
	if err != nil {
		return nil, fmt.Errorf("序列化原始对象失败: %w", err)
	}
	b, err := toJSONValue(modified)
	if err != nil {
		return nil, fmt.Errorf("序列化修改后对象失败: %w", err)
	}

	ops := make([]Operation, 0)
	if err := appendDiff("", a, b, &ops); err != nil {
		return nil, err
	}
	return json.Marshal(ops)
}

func toJSONValue(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func appendDiff(path string, a, b any, ops *[]Operation) error {
	if reflect.DeepEqual(a, b) {
		return nil
	}

	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return appendReplace(path, b, ops)
		}
		keySet := make(map[string]struct{}, len(av)+len(bv))
		for k := range av {
			keySet[k] = struct{}{}
		}
		for k := range bv {
			keySet[k] = struct{}{}
		}
		keys := make([]string, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			childPath := path + "/" + escapePointerSegment(k)
			oldVal, oldOK := av[k]
			newVal, newOK := bv[k]
			switch {
			case oldOK && !newOK:
				*ops = append(*ops, Operation{Op: "remove", Path: childPath})
			case !oldOK && newOK:
				if err := appendAdd(childPath, newVal, ops); err != nil {
					return err
				}
			default:
				if err := appendDiff(childPath, oldVal, newVal, ops); err != nil {
					return err
				}
			}
		}
		return nil

	case []any:
		bv, ok := b.([]any)
		if !ok {
			return appendReplace(path, b, ops)
		}
		common := len(av)
		if len(bv) < common {
			common = len(bv)
		}
		for i := 0; i < common; i++ {
			childPath := fmt.Sprintf("%s/%d", path, i)
			if err := appendDiff(childPath, av[i], bv[i], ops); err != nil {
				return err
			}
		}
		if len(bv) > len(av) {
			for i := len(av); i < len(bv); i++ {
				childPath := fmt.Sprintf("%s/%d", path, i)
				if err := appendAdd(childPath, bv[i], ops); err != nil {
					return err
				}
			}
		} else {
			for i := len(av) - 1; i >= len(bv); i-- {
				childPath := fmt.Sprintf("%s/%d", path, i)
				*ops = append(*ops, Operation{Op: "remove", Path: childPath})
			}
		}
		return nil

	default:
		return appendReplace(path, b, ops)
	}
}

func appendAdd(path string, value any, ops *[]Operation) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	*ops = append(*ops, Operation{Op: "add", Path: path, Value: raw})
	return nil
}

func appendReplace(path string, value any, ops *[]Operation) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	*ops = append(*ops, Operation{Op: "replace", Path: path, Value: raw})
	return nil
}

func escapePointerSegment(segment string) string {
	segment = strings.ReplaceAll(segment, "~", "~0")
	return strings.ReplaceAll(segment, "/", "~1")
}
