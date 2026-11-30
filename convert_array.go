package qngg

import (
	"fmt"
	"reflect"
)

// jsArrayToGoConverter handles array conversions with better error handling and performance.
type jsArrayToGoConverter struct {
	tracker    *convTracker
	input      *Value
	targetType reflect.Type // nil for any
}

func (ac *jsArrayToGoConverter) Convert() (any, error) {
	jsArray := ac.input
	if !jsArray.IsArray() {
		return nil, newJsToGoErr(ac.input, newInvalidJsInputErr("array", jsArray), "Array")
	}

	if ac.targetType == nil {
		return ac.convertToInterface(jsArray)
	}

	switch ac.targetType.Kind() {
	case reflect.Slice:
		return ac.convertToSlice(jsArray)
	case reflect.Array:
		return ac.convertToArray(jsArray)
	default:
		return ac.convertViaJSON(jsArray)
	}
}

// forEachElem converts each element of jsArray to elemType: it calls start
// with the number of elements, then set with the index and Go value of each.
func (ac *jsArrayToGoConverter) forEachElem(
	jsArray *Value,
	elemType reflect.Type,
	start func(n int) error,
	set func(i int, goElem any),
) error {
	items, err := jsArray.arrayItems()
	if err != nil {
		return newJsToGoErr(jsArray, err, "array/set elements")
	}
	defer jsArray.rt.freeBulk(items)

	if err := start(len(items.vals)); err != nil {
		return err
	}

	for i := range items.vals {
		goElem, err := elemToGo(ac.tracker, &items.vals[i], elemType)
		if err != nil {
			return newJsToGoErr(jsArray, err, fmt.Sprintf("array/set element at index %d", i))
		}

		set(i, goElem)
	}

	return nil
}

func (ac *jsArrayToGoConverter) convertToInterface(jsArray *Value) (any, error) {
	var result []any

	err := ac.forEachElem(jsArray, nil,
		func(n int) error {
			result = make([]any, n)

			return nil
		},
		func(i int, goElem any) { result[i] = goElem })
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (ac *jsArrayToGoConverter) convertToSlice(jsArray *Value) (any, error) {
	elemType := ac.targetType.Elem()

	var sliceValue reflect.Value

	err := ac.forEachElem(jsArray, elemType,
		func(n int) error {
			sliceValue = reflect.MakeSlice(ac.targetType, n, n)

			return nil
		},
		func(i int, goElem any) {
			if goElem != nil {
				sliceValue.Index(i).Set(reflect.ValueOf(goElem))
			}
		})
	if err != nil {
		return nil, err
	}

	return sliceValue.Interface(), nil
}

func (ac *jsArrayToGoConverter) convertToArray(jsArray *Value) (any, error) {
	elemType := ac.targetType.Elem()
	goArrayLen := ac.targetType.Len()
	goArrayValue := reflect.New(ac.targetType).Elem()

	err := ac.forEachElem(jsArray, elemType,
		func(n int) error {
			if n > goArrayLen {
				return fmt.Errorf("JS array/set length (%d) exceeds Go array length (%d)", n, goArrayLen)
			}

			return nil
		},
		func(i int, goElem any) {
			if goElem != nil {
				goArrayValue.Index(i).Set(reflect.ValueOf(goElem))
			}
		})
	if err != nil {
		return nil, err
	}

	return goArrayValue.Interface(), nil
}

func (ac *jsArrayToGoConverter) convertViaJSON(jsArray *Value) (any, error) {
	jsonString, err := jsArray.jsonStringify()
	if err != nil {
		return nil, newJsStringifyErr("array", err)
	}

	temp := reflect.New(ac.targetType).Interface()
	if err = unmarshalJSON(jsonString, temp); err != nil {
		return nil, fmt.Errorf("can not unmarshal json: %w, input=%s", err, jsonString)
	}

	return reflect.ValueOf(temp).Elem().Interface(), nil
}
