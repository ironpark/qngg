package qngg

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJsNumericToGoConverterErrorHandling(t *testing.T) {
	testCases := []struct {
		name       string
		targetType reflect.Type
		floatVal   float64
		expectErr  bool
		errMsg     string
	}{
		// Valid numeric types (should not error)
		{
			name:       "valid_int_type",
			targetType: reflect.TypeFor[int](),
			floatVal:   42.0,
			expectErr:  false,
		},
		{
			name:       "valid_float64_type",
			targetType: reflect.TypeFor[float64](),
			floatVal:   3.14,
			expectErr:  false,
		},

		// Invalid types that will trigger FloatToInt error
		{
			name:       "string_type_error",
			targetType: reflect.TypeFor[string](),
			floatVal:   42.0,
			expectErr:  true,
			errMsg:     "unsupported numeric type: string",
		},
		{
			name:       "bool_type_error",
			targetType: reflect.TypeOf(true),
			floatVal:   1.0,
			expectErr:  true,
			errMsg:     "unsupported numeric type: bool",
		},
		{
			name:       "slice_type_error",
			targetType: reflect.TypeFor[[]int](),
			floatVal:   42.0,
			expectErr:  true,
			errMsg:     "unsupported numeric type: slice",
		},
		{
			name:       "map_type_error",
			targetType: reflect.TypeFor[map[string]int](),
			floatVal:   42.0,
			expectErr:  true,
			errMsg:     "unsupported numeric type: map",
		},
		{
			name:       "struct_type_error",
			targetType: reflect.TypeOf(struct{}{}),
			floatVal:   42.0,
			expectErr:  true,
			errMsg:     "unsupported numeric type: struct",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := convertFloatToGo(tc.floatVal, tc.targetType)

			if tc.expectErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.errMsg)
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
			}
		})
	}
}

// TestJsArrayToGoConverterErrorWrapping tests that errors are properly wrapped with newJsToGoErr
func TestJsArrayToGoConverterErrorWrapping(t *testing.T) {
	rt := must(New())
	defer rt.Close()

	// Create a non-array value
	jsValue, err := rt.Eval(context.Background(), "123", WithFilename("test.js"))
	assert.NoError(t, err)
	defer jsValue.Free()

	_, err = jsArrayToGo(newConvTracker(), jsValue, reflect.TypeFor[[]int]())

	assert.Error(t, err)

	// Check error wrapping structure from newJsToGoErr
	assert.Contains(t, err.Error(), "cannot convert JS")
	assert.Contains(t, err.Error(), "Array")
	assert.Contains(t, err.Error(), "expected JS array, got Number=123")
}

// TestJsArrayToGoConverterJSONStringifyError tests the JSONStringify error.
func TestJsArrayToGoConverterJSONStringifyError(t *testing.T) {
	rt := must(New())
	defer rt.Close()

	// Create a JS array with circular reference that will fail JSONStringify
	jsValue, err := rt.Eval(context.Background(), `
		const obj = {};
		obj.self = obj; // circular reference
		[obj]  // array containing circular reference object
	`, WithFilename("test.js"),
	)
	assert.NoError(t, err)
	defer jsValue.Free()

	// CustomUnmarshaler is a struct type (not slice/array) so it will trigger convertViaJSON
	type TestStruct struct {
		Value string
	}

	// This should trigger the JSONStringify error path in convertViaJSON
	_, err = toGo[TestStruct](jsValue)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "js array:")
}

// TestFloatToIntUintptrConversion tests the specific uintptr case.
func TestFloatToIntUintptrConversion(t *testing.T) {
	testCases := []struct {
		name        string
		floatVal    float64
		targetKind  reflect.Kind
		expected    any
		expectError bool
	}{
		{
			name:       "uintptr_conversion_positive",
			floatVal:   42.0,
			targetKind: reflect.Uintptr,
			expected:   uintptr(42),
		},
		{
			name:       "uintptr_conversion_zero",
			floatVal:   0.0,
			targetKind: reflect.Uintptr,
			expected:   uintptr(0),
		},
		{
			name:       "uintptr_conversion_large_value",
			floatVal:   0xdeadbeef,
			targetKind: reflect.Uintptr,
			expected:   uintptr(0xdeadbeef),
		},
		{
			name:        "unsupported_type",
			floatVal:    42.0,
			targetKind:  reflect.String,
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := floatToInt(tc.floatVal, tc.targetKind)

			if tc.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "unsupported numeric type")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, result)

				// Verify the type is correct
				assert.Equal(t, tc.targetKind, reflect.TypeOf(result).Kind())
			}
		})
	}
}

func TestStringToNumeric(t *testing.T) {
	t.Run("empty_string_error", func(t *testing.T) {
		result, err := stringToNumeric("", reflect.TypeFor[int]())
		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "empty string cannot be converted to number")
	})

	t.Run("pointer_type_error_propagation", func(t *testing.T) {
		ptrType := reflect.TypeFor[*int]()
		result, err := stringToNumeric("invalid_number", ptrType)
		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "cannot convert JS string")
	})

	t.Run("unsupported_type_error", func(t *testing.T) {
		result, err := stringToNumeric("42", reflect.TypeFor[string]())
		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "cannot convert JS string")
		assert.Contains(t, err.Error(), "string")
	})

	t.Run("invalid_string_parsing_errors", func(t *testing.T) {
		// Test invalid strings that can't be parsed as numbers
		invalidStrings := []string{
			"not_a_number",
			"42abc",
			"3.14.15",
			"--42",
			"++42",
			"4.2e",
			"abc123",
			"12.34.56",
		}

		targetTypes := []reflect.Type{
			reflect.TypeFor[int](),
			reflect.TypeFor[float32](),
			reflect.TypeFor[float64](),
		}

		for _, invalidStr := range invalidStrings {
			for _, targetType := range targetTypes {
				t.Run(fmt.Sprintf("invalid_%s_to_%s", invalidStr, targetType.Kind()), func(t *testing.T) {
					result, err := stringToNumeric(invalidStr, targetType)
					assert.Error(t, err)
					assert.Nil(t, result)
					assert.Contains(t, err.Error(), "cannot convert JS string")
				})
			}
		}
	})
}

// TestAnyToError tests the AnyToError function for panic recovery.
func TestAnyToError(t *testing.T) {
	t.Run("nil_input_returns_nil", func(t *testing.T) {
		result := anyToError(nil)
		assert.Nil(t, result)
	})

	t.Run("error_input_returns_same_error", func(t *testing.T) {
		originalErr := fmt.Errorf("original error message")
		result := anyToError(originalErr)

		assert.NotNil(t, result)
		assert.Equal(t, originalErr, result)
		assert.Same(t, originalErr, result) // Should be the exact same error instance
	})

	t.Run("other_input_wrapped_with_panic_prefix", func(t *testing.T) {
		testCases := []struct {
			name     string
			input    any
			expected string
		}{
			{
				name:     "simple_string",
				input:    "panic message",
				expected: "recovered from panic: panic message",
			},
			{
				name:     "multiline_string",
				input:    "line1\nline2\nline3",
				expected: "recovered from panic: line1\nline2\nline3",
			},
			{
				name:     "integer_value",
				input:    42,
				expected: "recovered from panic: 42",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				result := anyToError(tc.input)

				assert.NotNil(t, result)
				assert.Equal(t, tc.expected, result.Error())
			})
		}
	})
}

func TestCreateGoBindFuncType(t *testing.T) {
	t.Run("valid_functions", func(t *testing.T) {
		t.Run("nil_function_is_valid", func(t *testing.T) {
			var nilFunc func()
			fnType, err := createGoBindFuncType(reflect.TypeOf(nilFunc))
			assert.NoError(t, err)
			assert.NotNil(t, fnType)
			assert.Equal(t, reflect.Func, fnType.Kind())
		})

		t.Run("no_return_values", func(t *testing.T) {
			fn := func() {}
			fnType, err := createGoBindFuncType(reflect.TypeOf(fn))
			assert.NoError(t, err)
			assert.NotNil(t, fnType)
			assert.Equal(t, reflect.Func, fnType.Kind())
		})

		t.Run("single_return_value", func(t *testing.T) {
			fn := func() string { return "" }
			fnType, err := createGoBindFuncType(reflect.TypeOf(fn))
			assert.NoError(t, err)
			assert.NotNil(t, fnType)
			assert.Equal(t, reflect.Func, fnType.Kind())
		})

		t.Run("two_return_values_with_error", func(t *testing.T) {
			fn := func() (string, error) { return "", nil }
			fnType, err := createGoBindFuncType(reflect.TypeOf(fn))
			assert.NoError(t, err)
			assert.NotNil(t, fnType)
			assert.Equal(t, reflect.Func, fnType.Kind())
		})

		t.Run("single_error_return", func(t *testing.T) {
			fn := func() error { return nil }
			fnType, err := createGoBindFuncType(reflect.TypeOf(fn))
			assert.NoError(t, err)
			assert.NotNil(t, fnType)
			assert.Equal(t, reflect.Func, fnType.Kind())
		})
	})

	t.Run("invalid_samples", func(t *testing.T) {
		t.Run("non_function", func(t *testing.T) {
			_, err := createGoBindFuncType(reflect.TypeFor[string]())
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "expected GO type")
			assert.Contains(t, err.Error(), "function")
		})

		t.Run("integer", func(t *testing.T) {
			_, err := createGoBindFuncType(reflect.TypeFor[int]())
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "expected GO type")
			assert.Contains(t, err.Error(), "function")
		})
	})

	t.Run("unsafe_pointer_return", func(t *testing.T) {
		fn := func() unsafe.Pointer { return nil }
		_, err := createGoBindFuncType(reflect.TypeOf(fn))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "func return")
	})

	t.Run("unsafe_pointer_param", func(t *testing.T) {
		fn := func(unsafe.Pointer) {}
		_, err := createGoBindFuncType(reflect.TypeOf(fn))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "parameter 0 error")
		assert.Contains(t, err.Error(), "func param")
	})
}

func TestInvalid32BitValue(t *testing.T) {
	t.Run("reflect_Int", func(t *testing.T) {
		// Within bounds - should not error
		err := isValid32BitFloat(0, reflect.Int)
		assert.NoError(t, err)

		err = isValid32BitFloat(2147483647, reflect.Int) // math.MaxInt32
		assert.NoError(t, err)

		err = isValid32BitFloat(-2147483648, reflect.Int) // math.MinInt32
		assert.NoError(t, err)

		// Overflow - should error
		err = isValid32BitFloat(2147483648, reflect.Int) // math.MaxInt32 + 1
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "overflows")

		err = isValid32BitFloat(-2147483649, reflect.Int) // math.MinInt32 - 1
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "overflows")
	})

	t.Run("reflect_Uint", func(t *testing.T) {
		// Within bounds - should not error
		err := isValid32BitFloat(0, reflect.Uint)
		assert.NoError(t, err)

		err = isValid32BitFloat(4294967295, reflect.Uint) // math.MaxUint32
		assert.NoError(t, err)

		// Overflow - should error
		err = isValid32BitFloat(-1, reflect.Uint)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "overflows")

		err = isValid32BitFloat(4294967296, reflect.Uint) // math.MaxUint32 + 1
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "overflows")
	})

	t.Run("other_kinds_use_uint_bounds", func(t *testing.T) {
		err := isValid32BitFloat(1000, reflect.String) // any non-Int kind
		assert.NoError(t, err)

		err = isValid32BitFloat(-1, reflect.String) // should fail with uint bounds
		assert.Error(t, err)
	})
}

func createChannelValue(t *testing.T, ctx *Runtime) (
	waitChan chan struct{},
	goChan chan int,
	jsChan *Value,
) {
	waitChan = make(chan struct{}, 1)
	goChan = make(chan int)
	chType := reflect.TypeOf(goChan)
	chValue := reflect.ValueOf(goChan)
	jsChan = must(channelToJSObjectValue(ctx, chType, chValue))
	assert.True(t, jsChan.IsObject())
	noErr(ctx.Global().Set("goChan", jsChan))

	return waitChan, goChan, jsChan
}

func TestChannelToJSObjectValue(t *testing.T) {
	rt := must(New())
	defer rt.Close()
	ctx := rt

	t.Run("NilChannelHandling", func(t *testing.T) {
		var nilChan chan int
		chType := reflect.TypeOf(nilChan)
		chValue := reflect.ValueOf(nilChan)
		result, err := channelToJSObjectValue(ctx, chType, chValue)
		require.NoError(t, err)
		defer result.Free()
		assert.True(t, result.IsNull())
	})

	t.Run("BidirectionalChannelProperties", func(t *testing.T) {
		ch := make(chan string, 5)
		chRType := reflect.TypeOf(ch)
		chRValue := reflect.ValueOf(ch)
		chValue, err := channelToJSObjectValue(ctx, chRType, chRValue)
		require.NoError(t, err)

		assert.True(t, chValue.IsObject())
		noErr(ctx.Global().Set("ch", chValue))

		result, err := ctx.Eval(context.Background(), `
			([
				ch.type,
				ch.elementType,
				ch.canSend,
				ch.canReceive,
				ch.length(),
				ch.capacity(),
				typeof ch.send,
				typeof ch.receive,
				typeof ch.close,
				typeof ch.length,
				typeof ch.capacity,
			])
		`, WithFilename("test.js"),
		)

		require.NoError(t, err)
		defer result.Free()
		assert.True(t, result.IsArray())
		assert.Equal(t, int64(11), result.Len())
		resultJson := must(result.jsonStringify())
		assert.Equal(t, "[\"channel\",\"string\",true,true,0,5,\"function\",\"function\",\"function\",\"function\",\"function\"]", resultJson)
	})
}

func TestGoChannelToJs(t *testing.T) {
	t.Run("SendErrorNoReceiverReady", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		_, _, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()
		_, err := ctx.Eval(context.Background(), `
			setTimeout(() => { goChan.send(1) }, 100);
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
	})

	t.Run("SendErrorBufferFull", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt
		_, goChan, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()
		go func() {
			goChan <- 1
		}()

		// ensure the goroutine has sent the value
		time.Sleep(10 * time.Millisecond)
		_, err := ctx.Eval(context.Background(), `
			setTimeout(() => { goChan.send(1) }, 100);
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
	})

	t.Run("SendErrorChannelClosed", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt
		_, goChan, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()
		close(goChan)
		_, err := ctx.Eval(context.Background(), `
			setTimeout(() => { goChan.send(1) }, 100);
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
	})

	t.Run("SendSuccess", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		waitChan, goChan, jsChan := createChannelValue(t, ctx)
		go func() {
			value := <-goChan
			waitChan <- struct{}{}
			assert.Equal(t, 1, value)
		}()

		defer jsChan.Free()
		must(ctx.Eval(context.Background(), `
			setTimeout(() => { goChan.send(1) }, 100);
		`, WithFilename("test.js"),
		))
		<-waitChan
	})

	t.Run("ReceiveErrorNoData", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		_, _, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()
		_, err := ctx.Eval(context.Background(), `
			goChan.receive();
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "channel receive would block: buffer empty or no sender ready")
	})

	t.Run("ReceiveErrorClosedChannel", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		_, goChan, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()

		close(goChan)

		_, err := ctx.Eval(context.Background(), `
			goChan.receive();
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "channel is closed")
	})

	t.Run("ReceiveSuccess", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		_, goChan, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()

		go func() {
			goChan <- 42
		}()

		// ensure the goroutine has sent the value
		time.Sleep(10 * time.Millisecond)
		result := must(ctx.Eval(context.Background(), `
			goChan.receive();
		`, WithFilename("test.js"),
		))
		defer result.Free()

		assert.True(t, result.IsNumber())
		receivedValue := result.Int32()
		assert.Equal(t, int32(42), receivedValue)
	})

	t.Run("ReceiveMultipleValues", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		goChan := make(chan int, 3)
		chType := reflect.TypeOf(goChan)
		chValue := reflect.ValueOf(goChan)
		jsChan := must(channelToJSObjectValue(ctx, chType, chValue))
		assert.True(t, jsChan.IsObject())
		noErr(ctx.Global().Set("goChan", jsChan))

		for i := 1; i <= 3; i++ {
			goChan <- i * 10
		}

		for i := 1; i <= 3; i++ {
			result := must(ctx.Eval(context.Background(), `
				goChan.receive();
			`, WithFilename("test.js"),
			))
			assert.True(t, result.IsNumber())
			receivedValue := result.Int32()
			assert.Equal(t, int32(i*10), receivedValue)
			result.Free()
		}

		// Next receive should block (no more data)
		_, err := ctx.Eval(context.Background(), `
			goChan.receive();
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "channel receive would block: buffer empty or no sender ready")
	})

	t.Run("ReceiveFromBufferedChannel", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		bufferedChan := make(chan int, 3)
		chType := reflect.TypeOf(bufferedChan)
		chValue := reflect.ValueOf(bufferedChan)
		jsChan := must(channelToJSObjectValue(ctx, chType, chValue))
		noErr(ctx.Global().Set("bufferedChan", jsChan))

		bufferedChan <- 100
		bufferedChan <- 200
		bufferedChan <- 300

		for i, expected := range []int{100, 200, 300} {
			result := must(ctx.Eval(context.Background(), `
				bufferedChan.receive();
			`, WithFilename("test.js"),
			))
			assert.True(t, result.IsNumber(), "Result %d should be a number", i)
			receivedValue := result.Int32()
			assert.Equal(t, int32(expected), receivedValue, "Received value %d should match expected", i)
			result.Free()
		}

		// Next receive should block since buffer is empty
		_, err := ctx.Eval(context.Background(), `
			bufferedChan.receive();
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "channel receive would block: buffer empty or no sender ready")
	})

	t.Run("CloseSuccessBidirectionalChannel", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		_, _, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()

		result := must(ctx.Eval(context.Background(), `
			goChan.close();
		`, WithFilename("test.js"),
		))
		defer result.Free()

		assert.True(t, result.IsUndefined() || result.IsNull())
	})

	t.Run("CloseSuccessSendOnlyChannel", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		bidirectionalChan := make(chan int)
		sendOnlyChan := (chan<- int)(bidirectionalChan)

		chType := reflect.TypeOf(sendOnlyChan)
		chValue := reflect.ValueOf(sendOnlyChan)
		jsChan := must(channelToJSObjectValue(ctx, chType, chValue))
		assert.True(t, jsChan.IsObject())
		noErr(ctx.Global().Set("sendOnlyChan", jsChan))

		result := must(ctx.Eval(context.Background(), `
			sendOnlyChan.close();
		`, WithFilename("test.js"),
		))
		defer result.Free()

		assert.True(t, result.IsUndefined() || result.IsNull())
	})

	t.Run("CloseErrorReceiveOnlyChannel", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		bidirectionalChan := make(chan int)
		receiveOnlyChan := (<-chan int)(bidirectionalChan)

		chType := reflect.TypeOf(receiveOnlyChan)
		chValue := reflect.ValueOf(receiveOnlyChan)
		jsChan := must(channelToJSObjectValue(ctx, chType, chValue))
		assert.True(t, jsChan.IsObject())
		noErr(ctx.Global().Set("receiveOnlyChan", jsChan))

		_, err := ctx.Eval(context.Background(), `
			receiveOnlyChan.close();
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "cannot close receive-only channel")
	})

	t.Run("CloseChannelTwice", func(t *testing.T) {
		rt := must(New())
		defer rt.Close()
		ctx := rt

		_, _, jsChan := createChannelValue(t, ctx)
		defer jsChan.Free()

		result1 := must(ctx.Eval(context.Background(), `
			goChan.close();
		`, WithFilename("test.js"),
		))
		defer result1.Free()
		assert.True(t, result1.IsUndefined() || result1.IsNull())

		// Second close should fail
		_, err := ctx.Eval(context.Background(), `
			goChan.close();
		`, WithFilename("test.js"),
		)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "close of closed channel")
	})
}

// Test data structures for struct conversion tests
type SimpleStruct struct {
	Name string
	Age  int
}

type StructWithMethods struct {
	Value int
}

func (s StructWithMethods) GetValue() int {
	return s.Value
}

func (s StructWithMethods) GetDoubleValue() int {
	return s.Value * 2
}

type StructWithPointerMethods struct {
	Value int
}

func (s StructWithPointerMethods) GetValue() int {
	return s.Value
}

func (s *StructWithPointerMethods) SetValue(v int) {
	s.Value = v
}

func (s *StructWithPointerMethods) GetValuePlusOne() int {
	return s.Value + 1
}

type StructWithJSONTags struct {
	PublicField    string `json:"public_field"`
	RenamedField   int    `json:"renamed"`
	OmittedField   string `json:"-"`
	DefaultField   bool
	EmptyTagField  string `json:""`
	CommaOnlyField string `json:","`
}

type EmbeddedStructTest struct {
	EmbeddedStruct
	NewField string
}

type EmbeddedPointerStructTest struct {
	*EmbeddedStruct
	ExtraField string
}

type EmbeddedStructWithUnsupportedField struct {
	Name     string
	BadField unsafe.Pointer
}

type EmbeddedPointerWithErrorTest struct {
	*EmbeddedStructWithUnsupportedField
	ExtraField string
}

type CustomInt int
type CustomUint uint
type CustomUint64 uint64
type CustomFloat32 float32
type CustomBool bool
type CustomString string
type CustomIntPtr int

func (c CustomInt) GetValue() int {
	return int(c)
}

func (c CustomString) String() string {
	return string(c)
}

type StructWithEmbeddedPrimitive struct {
	CustomInt
	CustomUint
	CustomUint64
	CustomFloat32
	CustomBool
	CustomString
	*CustomIntPtr
	ExtraField string
}

type AliasInt = int
type AliasString = string
type DefInt int
type DefString string

func (d DefInt) GetValue() int {
	return int(d)
}

func (d DefString) Upper() string {
	return strings.ToUpper(string(d))
}

type StructWithAliasEmbedded struct {
	AliasInt
	AliasString
	ExtraField string
}

type StructWithDefEmbedded struct {
	DefInt
	DefString
	ExtraField string
}

type StructWithInvalidMethod struct {
	Value int
}

// InvalidMethod has an unsupported signature that will cause FuncToJS to fail
func (s StructWithInvalidMethod) InvalidMethod() unsafe.Pointer {
	return unsafe.Pointer(&[]byte{1}[0]) // unsafe.Pointer is not supported by FuncToJS
}

type NestedLevel struct {
	Level int
	Data  map[string]any
	Next  *NestedLevel
}

func createNestedStructure(depth int) any {
	root := &NestedLevel{
		Level: 0,
		Data:  map[string]any{"key0": "value0"},
	}

	current := root
	for i := 1; i < depth; i++ {
		current.Next = &NestedLevel{
			Level: i,
			Data:  map[string]any{fmt.Sprintf("key%d", i): fmt.Sprintf("value%d", i)},
		}
		current = current.Next
	}

	return root
}

func testValueConversion(t *testing.T, ctx *Runtime, input any, validator func(*Value)) {
	result, err := ctx.ToValue(input)
	require.NoError(t, err, "ToJSValue should not return error for input %T: %v", input, input)
	require.NotNil(t, result, "ToJSValue should not return nil for input %T: %v", input, input)
	defer result.Free()
	validator(result)
}

func testErrorCase(t *testing.T, ctx *Runtime, input any, expectedErrorSubstring string) {
	result, err := ctx.ToValue(input)
	if result != nil {
		result.Free()
	}
	require.Error(t, err, "ToJSValue should return error for input %T: %v", input, input)
	if expectedErrorSubstring != "" {
		assert.Contains(t, err.Error(), expectedErrorSubstring)
	}
}

func testNumberValue(t *testing.T, ctx *Runtime, input any, expected int64) {
	testValueConversion(t, ctx, input, func(result *Value) {
		assert.True(t, result.IsNumber(), "Expected number for input %T: %v", input, input)
		assert.Equal(t, expected, result.Int64(), "Number value mismatch for input %T: %v", input, input)
	})
}

func testFloatValue(t *testing.T, ctx *Runtime, input any, expected float64, tolerance float64) {
	testValueConversion(t, ctx, input, func(result *Value) {
		assert.True(t, result.IsNumber(), "Expected number for input %T: %v", input, input)
		actual := result.Float64()
		if math.IsNaN(expected) {
			assert.True(t, math.IsNaN(actual), "Expected NaN for input %T: %v", input, input)
		} else if math.IsInf(expected, 0) {
			assert.True(t, math.IsInf(actual, int(math.Copysign(1, expected))), "Expected infinity for input %T: %v", input, input)
		} else {
			assert.InDelta(t, expected, actual, tolerance, "Float value mismatch for input %T: %v", input, input)
		}
	})
}

func TestJSValueConversion(t *testing.T) {
	runtime := must(New())
	defer runtime.Close()
	ctx := runtime

	t.Run("NumericTypes", func(t *testing.T) {
		t.Run("SignedIntegers", func(t *testing.T) {
			// Consolidated test for all signed integer types
			integerTests := []struct {
				name   string
				values any
			}{
				{"Int8", []int8{0, 1, -1, 42, -42, math.MaxInt8, math.MinInt8}},
				{"Int16", []int16{0, 1, -1, 42, -42, math.MaxInt16, math.MinInt16}},
				{"Int", []int{0, 1, -1, 42, -42}},
				{"Int64Standard", []int64{0, 1, -1, 42, -42, 1<<53 - 1, -(1<<53 - 1)}},
			}

			for _, test := range integerTests {
				t.Run(test.name, func(t *testing.T) {
					switch values := test.values.(type) {
					case []int8:
						for _, v := range values {
							testNumberValue(t, ctx, v, int64(v))
						}
					case []int16:
						for _, v := range values {
							testNumberValue(t, ctx, v, int64(v))
						}
					case []int:
						for _, v := range values {
							testNumberValue(t, ctx, v, int64(v))
						}
					case []int64:
						for _, v := range values {
							testNumberValue(t, ctx, v, v)
						}
					}
				})
			}

			t.Run("ByteRuneComplexTypes", func(t *testing.T) {
				jsValue, err := runtime.ToValue([]byte("hello world"))
				require.NoError(t, err)
				defer jsValue.Free()

				assert.NotNil(t, jsValue)
				assert.True(t, jsValue.IsArrayBuffer())
			})

			// Special handling for int32 (uses Int32() method)
			t.Run("Int32", func(t *testing.T) {
				testValues := []int32{0, 1, -1, 42, -42, math.MaxInt32, math.MinInt32}
				for _, v := range testValues {
					testValueConversion(t, ctx, v, func(result *Value) {
						assert.True(t, result.IsNumber())
						assert.Equal(t, v, result.Int32())
					})
				}
			})

			t.Run("Uintptr", func(t *testing.T) {
				val := goNumberToJs[uintptr](ctx, 42)
				assert.True(t, val.IsNumber(), "Uintptr should be converted to number")
				retrieved := val.Int64()
				assert.Equal(t, int64(42), retrieved, "Uintptr value should match")
			})

			// Test precision limits with very large int64 values
			t.Run("Int64LargeValues", func(t *testing.T) {
				largeValues := []int64{math.MaxInt64, math.MinInt64}
				for _, v := range largeValues {
					testValueConversion(t, ctx, v, func(result *Value) {
						assert.True(t, result.IsNumber())
						retrieved := result.Int64()
						assert.NotEqual(t, 0, retrieved, "Large int64 should not become 0")
					})
				}
			})

			t.Run("MaxUint64", func(t *testing.T) {
				val := goNumberToJs[uint64](ctx, math.MaxUint64)
				assert.True(t, val.IsBigInt())
				retrieved := val.BigInt().Uint64()
				var expected uint64 = math.MaxUint64
				assert.Equal(t, expected, retrieved, "MaxUint64 should match")
			})
		})

		t.Run("UnsignedIntegers", func(t *testing.T) {
			// Consolidated test for unsigned integer types
			unsignedTests := []struct {
				name   string
				values any
			}{
				{"Uint8", []uint8{0, 1, 42, math.MaxUint8}},
				{"Uint16", []uint16{0, 1, 42, math.MaxUint16}},
				{"Uint", []uint{0, 1, 42}},
			}

			for _, test := range unsignedTests {
				t.Run(test.name, func(t *testing.T) {
					switch values := test.values.(type) {
					case []uint8:
						for _, v := range values {
							testNumberValue(t, ctx, v, int64(v))
						}
					case []uint16:
						for _, v := range values {
							testNumberValue(t, ctx, v, int64(v))
						}
					case []uint:
						for _, v := range values {
							testNumberValue(t, ctx, v, int64(v))
						}
					}
				})
			}

			// Special handling for uint32 (uses Uint32() method)
			t.Run("Uint32", func(t *testing.T) {
				testValues := []uint32{0, 1, 42, math.MaxUint32}
				for _, v := range testValues {
					testValueConversion(t, ctx, v, func(result *Value) {
						assert.True(t, result.IsNumber())
						assert.Equal(t, v, result.Uint32())
					})
				}
			})

			t.Run("Uint64", func(t *testing.T) {
				// Values that fit safely in int64 range
				t.Run("SmallValues", func(t *testing.T) {
					smallValues := []uint64{0, 1, 42, 1<<53 - 1}
					for _, v := range smallValues {
						testNumberValue(t, ctx, v, int64(v))
					}
				})

				// Large values requiring float64 representation
				t.Run("LargeValues", func(t *testing.T) {
					largeValues := []uint64{uint64(math.MaxInt64) + 1, math.MaxUint64}
					for _, v := range largeValues {
						testValueConversion(t, ctx, v, func(result *Value) {
							assert.True(t, result.IsNumber())
							retrieved := result.Float64()
							assert.NotEqual(t, 0.0, retrieved, "Large uint64 should not become 0")
						})
					}
				})
			})

			t.Run("Uintptr", func(t *testing.T) {
				testValues := []uintptr{0, 1, 42, 0xdeadbeef}
				for _, v := range testValues {
					testNumberValue(t, ctx, v, int64(v))
				}
			})
		})

		t.Run("FloatingPoint", func(t *testing.T) {
			t.Run("Float32", func(t *testing.T) {
				testValues := []float32{0.0, 1.0, -1.0, 42.5, -42.5, math.MaxFloat32, math.SmallestNonzeroFloat32}
				for _, v := range testValues {
					testFloatValue(t, ctx, v, float64(v), 1e-6)
				}
			})

			t.Run("Float64", func(t *testing.T) {
				testValues := []float64{0.0, 1.0, -1.0, 42.5, -42.5, math.MaxFloat64, math.SmallestNonzeroFloat64}
				for _, v := range testValues {
					testFloatValue(t, ctx, v, v, 1e-15)
				}
			})

			t.Run("SpecialFloatingPointValues", func(t *testing.T) {
				specialValues := []struct {
					name  string
					value float64
				}{
					{"PositiveInfinity", math.Inf(1)},
					{"NegativeInfinity", math.Inf(-1)},
					{"NaN", math.NaN()},
					{"NegativeZero", math.Copysign(0, -1)},
				}

				for _, test := range specialValues {
					t.Run(test.name, func(t *testing.T) {
						testFloatValue(t, ctx, test.value, test.value, 0)
					})
				}
			})
		})

		t.Run("ComplexNumbers", func(t *testing.T) {
			complexTests := []struct {
				name  string
				input any
				real  float64
				imag  float64
			}{
				{"Complex64Zero", complex64(0), 0, 0},
				{"Complex64Simple", complex64(3 + 4i), 3, 4},
				{"Complex128Zero", complex128(0), 0, 0},
				{"Complex128Simple", complex128(3.14 + 2.71i), 3.14, 2.71},
			}

			for _, test := range complexTests {
				t.Run(test.name, func(t *testing.T) {
					testValueConversion(t, ctx, test.input, func(result *Value) {
						assert.True(t, result.IsObject(), "Complex number should be object")
						obj := result.Clone()
						defer obj.Free()

						realProp := must(obj.Get("real"))
						defer realProp.Free()
						assert.True(t, realProp.IsNumber(), "Real part should be number")
						assert.InDelta(t, test.real, realProp.Float64(), 1e-10)

						imagProp := must(obj.Get("imag"))
						defer imagProp.Free()
						assert.True(t, imagProp.IsNumber(), "Imaginary part should be number")
						assert.InDelta(t, test.imag, imagProp.Float64(), 1e-10)
					})
				})
			}
		})
	})

	t.Run("SpecializedTypes", func(t *testing.T) {
		t.Run("TimeValues", func(t *testing.T) {
			now := time.Now()
			epoch := time.Unix(0, 0)

			t.Run("TimeByValue", func(t *testing.T) {
				testValueConversion(t, ctx, now, func(result *Value) {
					assert.True(t, result.IsDate(), "Time should convert to Date")
				})
			})

			t.Run("TimeByPointer", func(t *testing.T) {
				testValueConversion(t, ctx, &now, func(result *Value) {
					assert.True(t, result.IsDate(), "Time pointer should convert to Date")
				})
			})

			t.Run("NilTimePointer", func(t *testing.T) {
				var nilTime *time.Time
				testValueConversion(t, ctx, nilTime, func(result *Value) {
					assert.True(t, result.IsNull(), "nil time pointer should be null")
				})
			})

			t.Run("EpochTime", func(t *testing.T) {
				testValueConversion(t, ctx, epoch, func(result *Value) {
					assert.True(t, result.IsDate(), "Epoch time should convert to Date")
				})
			})
		})

		t.Run("NilBytes", func(t *testing.T) {
			var nilBytes []byte
			testValueConversion(t, ctx, nilBytes, func(result *Value) {
				assert.True(t, result.IsNull(), "nil byte slice should be null")
			})
		})

		t.Run("Channel", func(t *testing.T) {
			ch := make(chan string, 5)
			testValueConversion(t, ctx, ch, func(result *Value) {
				assert.True(t, result.IsObject(), "Channel should be object")
			})
		})
	})

	t.Run("CollectionTypes", func(t *testing.T) {
		t.Run("SliceTypes", func(t *testing.T) {
			t.Run("IntSlice", func(t *testing.T) {
				slice := []int{1, 2, 3, 4, 5}
				testValueConversion(t, ctx, slice, func(result *Value) {
					assert.True(t, result.IsArray(), "Int slice should be array")
					arr := result.Clone()
					defer arr.Free()

					for i, expected := range slice {
						elem := must(arr.Index(uint32(int64(i))))
						defer elem.Free()
						assert.True(t, elem.IsNumber(), "Array element should be number")
						assert.Equal(t, int64(expected), elem.Int64())
					}
				})
			})

			t.Run("StringSlice", func(t *testing.T) {
				slice := []string{"hello", "world", "test"}
				testValueConversion(t, ctx, slice, func(result *Value) {
					assert.True(t, result.IsArray(), "String slice should be array")
					arr := result.Clone()
					defer arr.Free()

					for i, expected := range slice {
						elem := must(arr.Index(uint32(int64(i))))
						defer elem.Free()
						assert.True(t, elem.IsString(), "Array element should be string")
						assert.Equal(t, expected, elem.String())
					}
				})
			})

			t.Run("EmptySlice", func(t *testing.T) {
				var emptySlice []int
				testValueConversion(t, ctx, emptySlice, func(result *Value) {
					assert.True(t, result.IsNull(), "Empty slice should be null")
				})
			})

			t.Run("NilSlice", func(t *testing.T) {
				var nilSlice []string
				testValueConversion(t, ctx, nilSlice, func(result *Value) {
					assert.True(t, result.IsNull(), "nil slice should be null")
				})
			})
		})

		t.Run("ArrayTypes", func(t *testing.T) {
			t.Run("IntArray", func(t *testing.T) {
				arr := [3]int{1, 2, 3}
				testValueConversion(t, ctx, arr, func(result *Value) {
					assert.True(t, result.IsArray(), "Int array should be array")
					jsArr := result.Clone()
					defer jsArr.Free()

					for i, expected := range arr {
						elem := must(jsArr.Index(uint32(int64(i))))
						defer elem.Free()
						assert.True(t, elem.IsNumber(), "Array element should be number")
						assert.Equal(t, int64(expected), elem.Int64())
					}
				})
			})

			t.Run("StringArray", func(t *testing.T) {
				arr := [2]string{"hello", "world"}
				testValueConversion(t, ctx, arr, func(result *Value) {
					assert.True(t, result.IsArray(), "String array should be array")
					jsArr := result.Clone()
					defer jsArr.Free()

					for i, expected := range arr {
						elem := must(jsArr.Index(uint32(int64(i))))
						defer elem.Free()
						assert.True(t, elem.IsString(), "Array element should be string")
						assert.Equal(t, expected, elem.String())
					}
				})
			})

			t.Run("EmptyArray", func(t *testing.T) {
				arr := [0]int{}
				testValueConversion(t, ctx, arr, func(result *Value) {
					assert.True(t, result.IsArray(), "Empty array should still be array")
				})
			})
		})

		t.Run("MapTypes", func(t *testing.T) {
			t.Run("StringKeyMap", func(t *testing.T) {
				m := map[string]int{
					"one":   1,
					"two":   2,
					"three": 3,
				}
				testValueConversion(t, ctx, m, func(result *Value) {
					assert.True(t, result.IsObject(), "Map should be object")
					obj := result.Clone()
					defer obj.Free()

					for key, expectedValue := range m {
						prop := must(obj.Get(key))
						defer prop.Free()
						assert.True(t, prop.IsNumber(), "Map value should be number")
						assert.Equal(t, int64(expectedValue), prop.Int64())
					}
				})
			})

			t.Run("NonStringKeyMap", func(t *testing.T) {
				m := map[int]string{
					1: "one",
					2: "two",
					3: "three",
				}
				testValueConversion(t, ctx, m, func(result *Value) {
					assert.True(t, result.IsObject(), "Map should be object")
					obj := result.Clone()
					defer obj.Free()

					for key, expectedValue := range m {
						keyStr := fmt.Sprintf("%d", key)
						prop := must(obj.Get(keyStr))
						defer prop.Free()
						assert.True(t, prop.IsString(), "Map value should be string")
						assert.Equal(t, expectedValue, prop.String())
					}
				})
			})

			t.Run("EmptyMap", func(t *testing.T) {
				m := make(map[string]int)
				testValueConversion(t, ctx, m, func(result *Value) {
					assert.True(t, result.IsObject(), "Empty map should be object")
				})
			})

			t.Run("NilMap", func(t *testing.T) {
				var nilMap map[string]int
				testValueConversion(t, ctx, nilMap, func(result *Value) {
					assert.True(t, result.IsNull(), "nil map should be null")
				})
			})
		})
	})

	t.Run("StructTypes", func(t *testing.T) {
		t.Run("SimpleStruct", func(t *testing.T) {
			s := SimpleStruct{Name: "John", Age: 30}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				nameProp := must(obj.Get("Name"))
				defer nameProp.Free()
				assert.True(t, nameProp.IsString(), "Name field should be string")
				assert.Equal(t, "John", nameProp.String())

				ageProp := must(obj.Get("Age"))
				defer ageProp.Free()
				assert.True(t, ageProp.IsNumber(), "Age field should be number")
				assert.Equal(t, int64(30), ageProp.Int64())
			})
		})

		t.Run("StructWithMethods", func(t *testing.T) {
			s := StructWithMethods{Value: 10}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Check field
				valueProp := must(obj.Get("Value"))
				defer valueProp.Free()
				assert.True(t, valueProp.IsNumber(), "Value field should be number")
				assert.Equal(t, int64(10), valueProp.Int64())

				// Check methods
				getValueProp := must(obj.Get("GetValue"))
				defer getValueProp.Free()
				assert.True(t, getValueProp.IsFunction(), "GetValue should be function")

				getDoubleValueProp := must(obj.Get("GetDoubleValue"))
				defer getDoubleValueProp.Free()
				assert.True(t, getDoubleValueProp.IsFunction(), "GetDoubleValue should be function")
			})
		})

		t.Run("StructWithPointerMethods", func(t *testing.T) {
			// Adding another level of indirection to ensure pointer resolution works correctly
			s1 := &StructWithPointerMethods{Value: 20}
			s2 := &s1
			testValueConversion(t, ctx, s2, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Check field
				valueProp := must(obj.Get("Value"))
				defer valueProp.Free()
				assert.True(t, valueProp.IsNumber(), "Value field should be number")
				assert.Equal(t, int64(20), valueProp.Int64())

				// Check value receiver method
				getValueProp := must(obj.Get("GetValue"))
				defer getValueProp.Free()
				assert.True(t, getValueProp.IsFunction(), "GetValue should be function")

				// Check pointer receiver methods
				setValueProp := must(obj.Get("SetValue"))
				defer setValueProp.Free()
				assert.True(t, setValueProp.IsFunction(), "SetValue should be function")

				getValuePlusOneProp := must(obj.Get("GetValuePlusOne"))
				defer getValuePlusOneProp.Free()
				assert.True(t, getValuePlusOneProp.IsFunction(), "GetValuePlusOne should be function")
			})
		})

		t.Run("StructWithJSONTags", func(t *testing.T) {
			s := StructWithJSONTags{
				PublicField:    "public",
				RenamedField:   42,
				OmittedField:   "omitted",
				DefaultField:   true,
				EmptyTagField:  "empty_tag",
				CommaOnlyField: "comma_only",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Check renamed field
				renamedProp := must(obj.Get("renamed"))
				defer renamedProp.Free()
				assert.True(t, renamedProp.IsNumber(), "Renamed field should be accessible")
				assert.Equal(t, int64(42), renamedProp.Int64())

				// Check public field
				publicProp := must(obj.Get("public_field"))
				defer publicProp.Free()
				assert.True(t, publicProp.IsString(), "Public field should be accessible")
				assert.Equal(t, "public", publicProp.String())

				// Check omitted field (should not exist)
				omittedProp := must(obj.Get("OmittedField"))
				defer omittedProp.Free()
				assert.True(t, omittedProp.IsUndefined(), "Omitted field should not exist")

				// Check default field (uses struct field name)
				defaultProp := must(obj.Get("DefaultField"))
				defer defaultProp.Free()
				assert.True(t, defaultProp.IsBool(), "Default field should be accessible")
				assert.True(t, defaultProp.Bool())
			})
		})

		t.Run("EmbeddedStruct", func(t *testing.T) {
			s := EmbeddedStructTest{
				Name: "embedded", Age: 25,
				NewField: "new",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Check embedded fields are accessible at top level
				nameProp := must(obj.Get("Name"))
				defer nameProp.Free()
				assert.True(t, nameProp.IsString(), "Embedded Name field should be accessible")
				assert.Equal(t, "embedded", nameProp.String())

				ageProp := must(obj.Get("Age"))
				defer ageProp.Free()
				assert.True(t, ageProp.IsNumber(), "Embedded Age field should be accessible")
				assert.Equal(t, int64(25), ageProp.Int64())

				// Check new field
				newFieldProp := must(obj.Get("NewField"))
				defer newFieldProp.Free()
				assert.True(t, newFieldProp.IsString(), "New field should be accessible")
				assert.Equal(t, "new", newFieldProp.String())
			})
		})

		t.Run("EmbeddedPointerStructNil", func(t *testing.T) {
			s := EmbeddedPointerStructTest{
				EmbeddedStruct: nil,
				ExtraField:     "extra",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Check embedded pointer fields are not accessible at top level
				nameProp := must(obj.Get("Name"))
				defer nameProp.Free()
				assert.True(t, nameProp.IsUndefined(), "Embedded pointer Name field should not be accessible")

				// Check extra field
				extraFieldProp := must(obj.Get("ExtraField"))
				defer extraFieldProp.Free()
				assert.True(t, extraFieldProp.IsString(), "Extra field should be accessible")
				assert.Equal(t, "extra", extraFieldProp.String())
			})
		})

		t.Run("EmbeddedPointerStruct", func(t *testing.T) {
			s := EmbeddedPointerStructTest{
				EmbeddedStruct: &EmbeddedStruct{Name: "pointer_embedded", Age: 30},
				ExtraField:     "extra",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Check embedded pointer fields are accessible at top level
				nameProp := must(obj.Get("Name"))
				defer nameProp.Free()
				assert.True(t, nameProp.IsString(), "Embedded pointer Name field should be accessible")
				assert.Equal(t, "pointer_embedded", nameProp.String())

				ageProp := must(obj.Get("Age"))
				defer ageProp.Free()
				assert.True(t, ageProp.IsNumber(), "Embedded pointer Age field should be accessible")
				assert.Equal(t, int64(30), ageProp.Int64())

				// Check extra field
				extraFieldProp := must(obj.Get("ExtraField"))
				defer extraFieldProp.Free()
				assert.True(t, extraFieldProp.IsString(), "Extra field should be accessible")
				assert.Equal(t, "extra", extraFieldProp.String())
			})
		})

		t.Run("EmbeddedPrimitiveTypes", func(t *testing.T) {
			s := StructWithEmbeddedPrimitive{
				CustomInt:     42,
				CustomUint:    100,
				CustomUint64:  math.MaxUint64,
				CustomFloat32: 3.14159,
				CustomBool:    true,
				CustomString:  "embedded_string",
				CustomIntPtr:  new(CustomIntPtr),
				ExtraField:    "extra",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				customIntProp := must(obj.Get("CustomInt"))
				defer customIntProp.Free()
				assert.True(t, customIntProp.IsNumber(), "Embedded CustomInt field should be accessible")
				assert.Equal(t, int64(42), customIntProp.Int64())

				customUintProp := must(obj.Get("CustomUint"))
				defer customUintProp.Free()
				assert.True(t, customUintProp.IsNumber(), "Embedded CustomUint field should be accessible")
				assert.Equal(t, int64(100), customUintProp.Int64())

				customUint64Prop := must(obj.Get("CustomUint64"))
				defer customUint64Prop.Free()
				assert.True(t, customUint64Prop.IsNumber(), "Embedded CustomUint64 field should be accessible")
				assert.Equal(t, float64(math.MaxUint64), customUint64Prop.Float64())

				customFloat32Prop := must(obj.Get("CustomFloat32"))
				defer customFloat32Prop.Free()
				assert.True(t, customFloat32Prop.IsNumber(), "Embedded CustomFloat32 field should be accessible")
				assert.InDelta(t, 3.14159, customFloat32Prop.Float64(), 0.0001)

				customBoolProp := must(obj.Get("CustomBool"))
				defer customBoolProp.Free()
				assert.True(t, customBoolProp.IsBool(), "Embedded CustomBool field should be accessible")
				assert.True(t, customBoolProp.Bool())

				customStringProp := must(obj.Get("CustomString"))
				defer customStringProp.Free()
				assert.True(t, customStringProp.IsString(), "Embedded CustomString field should be accessible")
				assert.Equal(t, "embedded_string", customStringProp.String())

				getValueProp := must(obj.Get("GetValue"))
				defer getValueProp.Free()
				assert.True(t, getValueProp.IsFunction(), "GetValue method should be accessible")

				stringMethodProp := must(obj.Get("String"))
				defer stringMethodProp.Free()
				assert.True(t, stringMethodProp.IsFunction(), "String method should be accessible")

				customIntPtrProp := must(obj.Get("CustomIntPtr"))
				defer customIntPtrProp.Free()
				assert.True(t, customIntPtrProp.IsNumber(), "Embedded CustomIntPtr field should be accessible")
				assert.Equal(t, int64(0), customIntPtrProp.Int64())

				extraFieldProp := must(obj.Get("ExtraField"))
				defer extraFieldProp.Free()
				assert.True(t, extraFieldProp.IsString(), "Extra field should be accessible")
				assert.Equal(t, "extra", extraFieldProp.String())
			})
		})

		t.Run("EmbeddedTypeAlias", func(t *testing.T) {
			s := StructWithAliasEmbedded{
				AliasInt:    100,
				AliasString: "alias_test",
				ExtraField:  "extra",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				aliasIntProp := must(obj.Get("AliasInt"))
				defer aliasIntProp.Free()
				assert.True(t, aliasIntProp.IsNumber(), "Embedded AliasInt field should be accessible")
				assert.Equal(t, int64(100), aliasIntProp.Int64())

				aliasStringProp := must(obj.Get("AliasString"))
				defer aliasStringProp.Free()
				assert.True(t, aliasStringProp.IsString(), "Embedded AliasString field should be accessible")
				assert.Equal(t, "alias_test", aliasStringProp.String())

				extraFieldProp := must(obj.Get("ExtraField"))
				defer extraFieldProp.Free()
				assert.True(t, extraFieldProp.IsString(), "Extra field should be accessible")
				assert.Equal(t, "extra", extraFieldProp.String())
			})
		})

		t.Run("EmbeddedTypeDefinition", func(t *testing.T) {
			s := StructWithDefEmbedded{
				DefInt:     200,
				DefString:  "def_test",
				ExtraField: "extra",
			}
			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				defIntProp := must(obj.Get("DefInt"))
				defer defIntProp.Free()
				assert.True(t, defIntProp.IsNumber(), "Embedded DefInt field should be accessible")
				assert.Equal(t, int64(200), defIntProp.Int64())

				defStringProp := must(obj.Get("DefString"))
				defer defStringProp.Free()
				assert.True(t, defStringProp.IsString(), "Embedded DefString field should be accessible")
				assert.Equal(t, "def_test", defStringProp.String())

				getValueProp := must(obj.Get("GetValue"))
				defer getValueProp.Free()
				assert.True(t, getValueProp.IsFunction(), "GetValue method should be accessible")

				upperProp := must(obj.Get("Upper"))
				defer upperProp.Free()
				assert.True(t, upperProp.IsFunction(), "Upper method should be accessible")

				extraFieldProp := must(obj.Get("ExtraField"))
				defer extraFieldProp.Free()
				assert.True(t, extraFieldProp.IsString(), "Extra field should be accessible")
				assert.Equal(t, "extra", extraFieldProp.String())
			})
		})
	})

	t.Run("StructFieldAndMethodProcessing", func(t *testing.T) {
		// Test struct with unexported fields
		t.Run("UnexportedFields", func(t *testing.T) {
			type StructWithUnexported struct {
				PublicField  string
				privateField string // This should be skipped
			}

			s := StructWithUnexported{
				PublicField:  "public",
				privateField: "private",
			}

			testValueConversion(t, ctx, s, func(result *Value) {
				assert.True(t, result.IsObject(), "Struct should be object")
				obj := result.Clone()
				defer obj.Free()

				// Public field should exist
				publicProp := must(obj.Get("PublicField"))
				defer publicProp.Free()
				assert.True(t, publicProp.IsString(), "Public field should exist")

				// Private field should not exist
				privateProp := must(obj.Get("privateField"))
				defer privateProp.Free()
				assert.True(t, privateProp.IsUndefined(), "Private field should not exist")
			})
		})

		t.Run("EmbeddedStructFieldError", func(t *testing.T) {
			// Test embedded struct with field that causes conversion error
			type BadEmbedded struct {
				UnsafePtr unsafe.Pointer
			}
			type StructWithBadEmbedded struct {
				BadEmbedded
				GoodField string
			}

			s := StructWithBadEmbedded{
				UnsafePtr: unsafe.Pointer(&[]byte{1}[0]),
				GoodField: "good",
			}

			testErrorCase(t, ctx, s, "unsafe.Pointer")
		})
	})
}

// Additional specific error path tests
func TestToJSValue_ErrorHandling(t *testing.T) {
	runtime := must(New())
	defer runtime.Close()
	ctx := runtime

	t.Run("ErrorValues", func(t *testing.T) {
		t.Run("StandardError", func(t *testing.T) {
			err := errors.New("test error")
			testValueConversion(t, ctx, err, func(result *Value) {
				assert.True(t, result.IsError(), "Expected error object")
			})
		})

		t.Run("NilError", func(t *testing.T) {
			var nilErr error
			testValueConversion(t, ctx, nilErr, func(result *Value) {
				assert.True(t, result.IsNull(), "nil error should be null")
			})
		})
	})

	type UnsupportedStruct struct {
		UnsafePtr unsafe.Pointer
	}

	// Test map with conversion error in value
	t.Run("ValueConversionError", func(t *testing.T) {
		badMap := map[string]UnsupportedStruct{
			"key1": {UnsafePtr: unsafe.Pointer(&[]byte{1}[0])},
		}
		testErrorCase(t, ctx, badMap, "unsafe.Pointer")
	})

	t.Run("ArrayElementConversionErrors", func(t *testing.T) {
		// Test array with element that causes conversion error
		t.Run("ArrayWithUnsupportedElements", func(t *testing.T) {
			unsafePtrs := [2]unsafe.Pointer{
				unsafe.Pointer(&[]byte{1}[0]),
				unsafe.Pointer(&[]byte{2}[0]),
			}
			testErrorCase(t, ctx, unsafePtrs, "unsafe.Pointer")
		})

		t.Run("SliceWithUnsupportedElements", func(t *testing.T) {
			unsafePtrSlice := []unsafe.Pointer{
				unsafe.Pointer(&[]byte{3}[0]),
				unsafe.Pointer(&[]byte{4}[0]),
			}
			testErrorCase(t, ctx, unsafePtrSlice, "unsafe.Pointer")
		})
	})

	t.Run("PointerCircularReference", func(t *testing.T) {
		// Test circular reference through addressable struct
		type AddressableStruct struct {
			Name string
			Self *AddressableStruct
		}

		root := AddressableStruct{Name: "root"}
		root.Self = &root

		testErrorCase(t, ctx, root, "recursive")
	})

	t.Run("TestDefaultReflectTypeError", func(t *testing.T) {
		type UnhandledType uintptr
		ut := UnhandledType(0x12345)
		testErrorCase(t, ctx, ut, "UnhandledType")
	})

	t.Run("StructMethodConversionError", func(t *testing.T) {
		s := StructWithInvalidMethod{Value: 42}
		testErrorCase(t, ctx, s, "struct method")
	})

	t.Run("UnsafePointerError", func(t *testing.T) {
		var unsafePtr unsafe.Pointer
		testErrorCase(t, ctx, unsafePtr, "cannot convert Go 'unsafe.Pointer'")
	})

	t.Run("DeeplyNestedStructures", func(t *testing.T) {
		const maxDepth = 10
		root := createNestedStructure(maxDepth)

		jsValue, err := runtime.ToValue(root)
		require.NoError(t, err)
		defer jsValue.Free()
		assert.True(t, jsValue.IsObject())
	})
}

type Calculator struct {
	Name string
}

func (c Calculator) Add(a, b int) int {
	return a + b
}

func (c Calculator) Multiply(a, b float64) (float64, error) {
	return a * b, nil
}

func (c Calculator) Sum(nums ...int) int {
	total := 0
	for _, num := range nums {
		total += num
	}
	return total
}

func (c Calculator) GetName() string {
	return c.Name
}

func (c *Calculator) SetName(name string) error {
	if name == "" {
		return errors.New("name cannot be empty")
	}
	c.Name = name
	return nil
}

func createAndRegisterJSFunc(t *testing.T, ctx *Runtime, name string, fn any) *Value {
	jsFunc := must(funcToJS(ctx, fn))
	assert.True(t, jsFunc.IsFunction())
	noErr(ctx.Global().Set(name, jsFunc))
	return jsFunc
}

func TestBasicConversion(t *testing.T) {
	_, ctx := setupTestContext(t)

	t.Run("InvalidTypes", func(t *testing.T) {
		_, err := funcToJS(ctx, "not a function")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected GO type function")
	})

	t.Run("FunctionTypes", func(t *testing.T) {
		// Simple function
		jsFunc := createAndRegisterJSFunc(t, ctx, "add", func(a, b int) int { return a + b })
		defer jsFunc.Free()
		result := must(ctx.Eval(context.Background(), "add(5, 3)", WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, int32(8), result.Int32())

		// Function with error
		jsFunc2 := createAndRegisterJSFunc(t, ctx, "divide", func(a, b float64) (float64, error) {
			if b == 0 {
				return 0, errors.New("division by zero")
			}
			return a / b, nil
		})
		defer jsFunc2.Free()
		result2 := must(ctx.Eval(context.Background(), "divide(10, 2)", WithFilename("test.js")))
		defer result2.Free()
		assert.InEpsilon(t, float64(5), result2.Float64(), 0.0001)

		_, err := ctx.Eval(context.Background(), "divide(10, 0)", WithFilename("test.js"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "division by zero")

		// Error-only return
		jsFunc3 := createAndRegisterJSFunc(t, ctx, "errorOnly", func(shouldError bool) error {
			if shouldError {
				return errors.New("test error")
			}
			return nil
		})
		defer jsFunc3.Free()
		result3 := must(ctx.Eval(context.Background(), "errorOnly(false)", WithFilename("test.js")))
		defer result3.Free()
		assert.True(t, result3.IsUndefined())

		// No return value
		jsFunc4 := createAndRegisterJSFunc(t, ctx, "print", func(msg string) { fmt.Printf("Message: %s\n", msg) })
		defer jsFunc4.Free()
		result4 := must(ctx.Eval(context.Background(), `print("hello")`, WithFilename("test.js")))
		defer result4.Free()
		assert.True(t, result4.IsUndefined())
	})

	t.Run("NilHandling", func(t *testing.T) {
		// Nil value
		result := must(funcToJS(ctx, nil))
		defer result.Free()
		assert.True(t, result.IsNull())

		// Nil function
		var nilFunc func()
		jsFunc := must(funcToJS(ctx, nilFunc))
		defer jsFunc.Free()
		assert.True(t, jsFunc.IsNull())

		// Nil function pointer
		var nilFuncPtr *func()
		jsNilPtr := must(funcToJS(ctx, nilFuncPtr))
		defer jsNilPtr.Free()
		assert.True(t, jsNilPtr.IsNull())
	})

	t.Run("FunctionPointer", func(t *testing.T) {
		addFunc := func(a, b int) int { return a + b }
		funcPtr := &addFunc
		jsFunc := createAndRegisterJSFunc(t, ctx, "funcPtr", funcPtr)
		defer jsFunc.Free()
		result := must(ctx.Eval(context.Background(), "funcPtr(7, 8)", WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, int32(15), result.Int32())
	})
}

func TestParameters(t *testing.T) {
	_, ctx := setupTestContext(t)

	t.Run("ParametersCountMismatch", func(t *testing.T) {
		createAndRegisterJSFunc(t, ctx, "manyParamFunc", func(a, b, c, d, e int) int {
			return a + b + c + d + e
		})

		result := must(ctx.Eval(context.Background(), `manyParamFunc(1, 2, 3, 4, 5)`, WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, int32(15), result.Int32())

		createAndRegisterJSFunc(t, ctx, "paramFunc", func(a, b, c int) int {
			return a + b + c
		})

		result2 := must(ctx.Eval(context.Background(), `paramFunc(10)`, WithFilename("test.js")))
		defer result2.Free()
		assert.Equal(t, int32(10), result2.Int32())

		createAndRegisterJSFunc(t, ctx, "paramFunc2", func(a int) int {
			return a * 2
		})

		result3 := must(ctx.Eval(context.Background(), `paramFunc2(5, 10, 15)`, WithFilename("test.js")))
		defer result3.Free()
		assert.Equal(t, int32(10), result3.Int32())
	})

	t.Run("InvalidParameterTypes", func(t *testing.T) {
		goFunc, err := funcToJS(ctx, func(x int, y ...int) int {
			return len(y) + 1
		})
		assert.NoError(t, err)
		noErr(ctx.Global().Set("testFunc", goFunc))
		_, err = ctx.Eval(context.Background(), `testFunc("invalid", 2)`, WithFilename("test.js"))
		require.Error(t, err)
	})

	t.Run("BasicParameterTypes", func(t *testing.T) {
		_ = createAndRegisterJSFunc(t, ctx, "basicTypesFunc", func(s string, i int, f float64, b bool) string {
			return fmt.Sprintf("string:%s,int:%d,float:%.1f,bool:%t", s, i, f, b)
		})

		result := must(ctx.Eval(context.Background(), `basicTypesFunc("test", 42, 3.14, true)`, WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, "string:test,int:42,float:3.1,bool:true", result.String())
	})

	t.Run("ComplexParameterTypes", func(t *testing.T) {
		t.Run("MapParameters", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "processData", func(data map[string]any) (string, error) {
				if len(data) == 0 {
					return "", errors.New("empty data")
				}
				return fmt.Sprintf("processed %d items, value=%v", len(data), data["value"]), nil
			})

			result := must(ctx.Eval(context.Background(), `processData({name: "test", value: 42})`, WithFilename("test.js")))
			defer result.Free()
			assert.Equal(t, "processed 2 items, value=42", result.String())

			_, err := ctx.Eval(context.Background(), `processData({})`, WithFilename("test.js"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "empty data")
		})

		t.Run("ArrayAndSliceParameters", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "arrayFunc", func(arr [3]int) string {
				return fmt.Sprintf("array: %v", arr)
			})

			result := must(ctx.Eval(context.Background(), `arrayFunc([1, 2, 3])`, WithFilename("test.js")))
			defer result.Free()
			assert.Contains(t, result.String(), "array:")
		})
	})

	t.Run("PointerParameters", func(t *testing.T) {
		t.Run("BasicPointerHandling", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "pointerFunc", func(ptr *int) string {
				if ptr == nil {
					return "nil"
				}
				return fmt.Sprintf("value: %d", *ptr)
			})

			result1 := must(ctx.Eval(context.Background(), `pointerFunc(42)`, WithFilename("test.js")))
			defer result1.Free()
			assert.Equal(t, "value: 42", result1.String())

			result2 := must(ctx.Eval(context.Background(), `pointerFunc(null)`, WithFilename("test.js")))
			defer result2.Free()
			assert.Equal(t, "nil", result2.String())

			result3 := must(ctx.Eval(context.Background(), `pointerFunc(undefined)`, WithFilename("test.js")))
			defer result3.Free()
			assert.Equal(t, "nil", result3.String())
		})

		t.Run("VariousPointerTypes", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "ptrStringFunc", func(ptr *string) string {
				if ptr == nil {
					return "nil"
				}
				return fmt.Sprintf("value: %s", *ptr)
			})

			result4 := must(ctx.Eval(context.Background(), `ptrStringFunc("hello")`, WithFilename("test.js")))
			defer result4.Free()
			assert.Equal(t, "value: hello", result4.String())

			_ = createAndRegisterJSFunc(t, ctx, "ptrParamFunc", func(ptr *float64) string {
				if ptr == nil {
					return "nil"
				}
				return fmt.Sprintf("value: %.2f", *ptr)
			})

			result5 := must(ctx.Eval(context.Background(), `ptrParamFunc(3.14159)`, WithFilename("test.js")))
			defer result5.Free()
			assert.Equal(t, "value: 3.14", result5.String())
		})

		t.Run("PointerConversionErrors", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "ptrFunc", func(ptr *string) string {
				if ptr == nil {
					return "nil"
				}
				return *ptr
			})

			_, err := ctx.Eval(context.Background(), `ptrFunc(new Date())`, WithFilename("test.js"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot convert JS function argument")
		})
	})

	t.Run("InterfaceParameters", func(t *testing.T) {
		t.Run("BasicInterfaceHandling", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "interfaceFunc", func(value any) string {
				return fmt.Sprintf("%T: %v", value, value)
			})

			tests := []struct {
				input    string
				contains string
			}{
				{`interfaceFunc(42)`, "42"},
				{`interfaceFunc("hello")`, "hello"},
				{`interfaceFunc(true)`, "true"},
				{`interfaceFunc({a: 1, b: "test"})`, "map"},
			}

			for _, test := range tests {
				result := must(ctx.Eval(context.Background(), test.input, WithFilename("test.js")))
				defer result.Free()
				assert.Contains(t, result.String(), test.contains)
			}
		})

		t.Run("InterfaceTypeDetection", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "anyFunc", func(value any) string {
				return fmt.Sprintf("%T: %v", value, value)
			})

			// Test whole number conversion to int
			result := must(ctx.Eval(context.Background(), `anyFunc(42)`, WithFilename("test.js")))
			defer result.Free()
			assert.Contains(t, result.String(), "int64: 42")

			// Test fractional number conversion to float64
			result2 := must(ctx.Eval(context.Background(), `anyFunc(3.14)`, WithFilename("test.js")))
			defer result2.Free()
			assert.Contains(t, result2.String(), "float64")
			assert.Contains(t, result2.String(), "3.14")
		})
	})

	t.Run("FunctionParameters", func(t *testing.T) {
		t.Run("CallbackFunctions", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "higherOrderFunc", func(callback func(int) (int, error), value int) (int, error) {
				return callback(value)
			})

			result := must(ctx.Eval(context.Background(), `higherOrderFunc(x => x * 2, 21)`, WithFilename("test.js")))
			defer result.Free()
			assert.Equal(t, int32(42), result.Int32())

			_, err := ctx.Eval(context.Background(), `higherOrderFunc(x => { throw new Error("callback error"); }, 10)`, WithFilename("test.js"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "callback error")
		})

		t.Run("FunctionConversionErrors", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "callbackTest", func(callback func() error) error {
				return callback()
			})

			_, err2 := ctx.Eval(context.Background(), `callbackTest(42)`, WithFilename("test.js"))
			require.Error(t, err2)
			assert.Contains(t, err2.Error(), "cannot convert JS function argument")
		})
	})

	t.Run("VariadicParameters", func(t *testing.T) {
		t.Run("BasicVariadicFunction", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "sumFunc", func(nums ...int) int {
				total := 0
				for _, num := range nums {
					total += num
				}
				return total
			})

			result1 := must(ctx.Eval(context.Background(), "sumFunc(1, 2, 3, 4, 5)", WithFilename("test.js")))
			defer result1.Free()
			assert.Equal(t, int32(15), result1.Int32())

			result2 := must(ctx.Eval(context.Background(), "sumFunc()", WithFilename("test.js")))
			defer result2.Free()
			assert.Equal(t, int32(0), result2.Int32())

			result3 := must(ctx.Eval(context.Background(), "sumFunc(42)", WithFilename("test.js")))
			defer result3.Free()
			assert.Equal(t, int32(42), result3.Int32())
		})

		t.Run("MixedVariadicFunction", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "partialSumFunc", func(prefix string, nums ...int) string {
				total := 0
				for _, num := range nums {
					total += num
				}
				return fmt.Sprintf("%s: %d", prefix, total)
			})

			result1 := must(ctx.Eval(context.Background(), `partialSumFunc("Total", 1, 2, 3)`, WithFilename("test.js")))
			defer result1.Free()
			assert.Equal(t, "Total: 6", result1.String())

			result2 := must(ctx.Eval(context.Background(), `partialSumFunc("Total")`, WithFilename("test.js")))
			defer result2.Free()
			assert.Equal(t, "Total: 0", result2.String())
		})

		t.Run("VariadicWithAnyType", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "formatFunc", func(format string, args ...any) string {
				return fmt.Sprintf(format, args...)
			})

			result := must(ctx.Eval(context.Background(), `formatFunc("Hello %s, you are %d years old", "John", 25)`, WithFilename("test.js")))
			defer result.Free()
			assert.Equal(t, "Hello John, you are 25 years old", result.String())
		})

		t.Run("VariadicConversionErrors", func(t *testing.T) {
			_ = createAndRegisterJSFunc(t, ctx, "variadicIntFunc", func(nums ...int8) string {
				total := int8(0)
				for _, num := range nums {
					total += num
				}
				return fmt.Sprintf("total: %d", total)
			})

			_, err := ctx.Eval(context.Background(), `variadicIntFunc(1, 2, 1000)`, WithFilename("test.js"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot convert JS function argument")
		})
	})
}

func TestReturnValues(t *testing.T) {
	_, ctx := setupTestContext(t)

	t.Run("BasicReturnTypes", func(t *testing.T) {
		t.Run("SingleReturn", func(t *testing.T) {
			jsFunc := createAndRegisterJSFunc(t, ctx, "nilFunc", func() any {
				return nil
			})
			defer jsFunc.Free()
			result := must(ctx.Eval(context.Background(), `nilFunc()`, WithFilename("test.js")))
			defer result.Free()
			assert.True(t, result.IsNull())
		})

		t.Run("FunctionReturn", func(t *testing.T) {
			jsFunc := createAndRegisterJSFunc(t, ctx, "returningFunc", func() func(int) int {
				return func(x int) int {
					return x * 3
				}
			})
			defer jsFunc.Free()
			result := must(ctx.Eval(context.Background(), `const func = returningFunc(); func(4)`, WithFilename("test.js")))
			defer result.Free()
			assert.Equal(t, int32(12), result.Int32())
		})
	})

	t.Run("SingleReturnWithNilError", func(t *testing.T) {
		jsFunc := createAndRegisterJSFunc(t, ctx, "singleReturnNilError", func() (string, error) {
			return "single", nil
		})
		defer jsFunc.Free()

		result := must(ctx.Eval(context.Background(), `singleReturnNilError()`, WithFilename("test.js")))
		defer result.Free()
		assert.Equal(t, "single", result.String())
	})

	t.Run("SingleReturnWithNonNilError", func(t *testing.T) {
		jsFunc := createAndRegisterJSFunc(t, ctx, "onlyNilError", func() error {
			return nil
		})
		defer jsFunc.Free()

		result := must(ctx.Eval(context.Background(), `onlyNilError()`, WithFilename("test.js")))
		defer result.Free()
		assert.True(t, result.IsUndefined())
	})

	t.Run("TwoReturnsWithNilError", func(t *testing.T) {
		jsFunc := createAndRegisterJSFunc(t, ctx, "twoReturnsNilError", func() (string, int, error) {
			return "success", 100, nil
		})
		defer jsFunc.Free()

		result := must(ctx.Eval(context.Background(), `twoReturnsNilError()`, WithFilename("test.js")))
		defer result.Free()
		assert.True(t, result.IsArray())

		elem0 := must(result.Index(uint32(0)))
		defer elem0.Free()
		assert.Equal(t, "success", elem0.String())

		elem1 := must(result.Index(uint32(1)))
		defer elem1.Free()
		assert.Equal(t, int32(100), elem1.Int32())
	})

	t.Run("MultipleNonErrorReturns", func(t *testing.T) {
		jsFunc := createAndRegisterJSFunc(t, ctx, "threeReturns", func() (string, int, bool) {
			return "test", 123, true
		})
		defer jsFunc.Free()

		result := must(ctx.Eval(context.Background(), `threeReturns()`, WithFilename("test.js")))
		defer result.Free()
		assert.True(t, result.IsArray())

		elem0 := must(result.Index(uint32(0)))
		defer elem0.Free()
		assert.Equal(t, "test", elem0.String())

		elem1 := must(result.Index(uint32(1)))
		defer elem1.Free()
		assert.Equal(t, int32(123), elem1.Int32())

		elem2 := must(result.Index(uint32(2)))
		defer elem2.Free()
		assert.Equal(t, true, elem2.Bool())
	})

	t.Run("FiveReturnsWithError", func(t *testing.T) {
		jsFunc := createAndRegisterJSFunc(t, ctx, "fiveReturns", func() (int, string, bool, float64, error) {
			return 1, "two", true, 4.5, nil
		})
		defer jsFunc.Free()

		result := must(ctx.Eval(context.Background(), `fiveReturns()`, WithFilename("test.js")))
		defer result.Free()
		assert.True(t, result.IsArray())

		// Should return array with 4 elements (error is popped)
		arrayLen := must(result.Get("length"))
		defer arrayLen.Free()
		assert.Equal(t, int32(4), arrayLen.Int32())

		elem0 := must(result.Index(uint32(0)))
		defer elem0.Free()
		assert.Equal(t, int32(1), elem0.Int32())

		elem1 := must(result.Index(uint32(1)))
		defer elem1.Free()
		assert.Equal(t, "two", elem1.String())

		elem2 := must(result.Index(uint32(2)))
		defer elem2.Free()
		assert.Equal(t, true, elem2.Bool())

		elem3 := must(result.Index(uint32(3)))
		defer elem3.Free()
		assert.Equal(t, 4.5, elem3.Float64())
	})

	t.Run("UnsupportedReturnTypes", func(t *testing.T) {
		t.Run("UnsafePointerReturnTypes", func(t *testing.T) {
			_, err4 := funcToJS(ctx, func() *unsafe.Pointer {
				return nil
			})
			require.Error(t, err4)
			assert.Contains(t, err4.Error(), "cannot convert Go func return 'unsafe.Pointer")

			_, err5 := funcToJS(ctx, func() **unsafe.Pointer {
				return nil
			})
			require.Error(t, err5)
			assert.Contains(t, err5.Error(), "cannot convert Go func return 'unsafe.Pointer")
		})

		t.Run("ArrayWithUnsupportedElements", func(t *testing.T) {
			_, err3 := funcToJS(ctx, func() [2]unsafe.Pointer {
				return [2]unsafe.Pointer{}
			})
			require.Error(t, err3)
			assert.Contains(t, err3.Error(), "cannot convert Go func return 'array: unsafe.Pointer' to JS")
		})

		t.Run("StructWithUnsupportedFields", func(t *testing.T) {
			type StructWithUnsafePtr struct {
				Name string
				Ptr  unsafe.Pointer
			}
			_, err2 := funcToJS(ctx, func() StructWithUnsafePtr {
				return StructWithUnsafePtr{Name: "test", Ptr: unsafe.Pointer(&[]byte{1}[0])}
			})
			require.Error(t, err2)
			assert.Contains(t, err2.Error(), "cannot convert Go 'qngg.StructWithUnsafePtr.Ptr' to JS")
			assert.Contains(t, err2.Error(), "cannot convert Go func return 'unsafe.Pointer")

			// Nested validation
			type StructWithNestedUnsafePtr struct {
				Field struct {
					PtrField unsafe.Pointer
				}
			}
			_, err5 := funcToJS(ctx, func() StructWithNestedUnsafePtr {
				return StructWithNestedUnsafePtr{}
			})
			require.Error(t, err5)
			assert.Contains(t, err5.Error(), "cannot convert Go 'qngg.StructWithNestedUnsafePtr.Field' to JS")
			assert.Contains(t, err5.Error(), "cannot convert Go func return 'unsafe.Pointer")
		})

		t.Run("ComplexNestedValidation", func(t *testing.T) {
			_, err := funcToJS(ctx, func() map[string]unsafe.Pointer {
				return nil
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot convert Go func return 'map value: unsafe.Pointer' to JS")

			type StructWithUnsafeField struct {
				Field unsafe.Pointer
			}
			_, err2 := funcToJS(ctx, func() StructWithUnsafeField {
				return StructWithUnsafeField{}
			})
			require.Error(t, err2)
			assert.Contains(t, err2.Error(), "cannot convert Go 'qngg.StructWithUnsafeField.Field' to JS")
			assert.Contains(t, err2.Error(), "cannot convert Go func return 'unsafe.Pointer'")
		})
	})
}

func TestMethodBinding(t *testing.T) {
	_, ctx := setupTestContext(t)

	t.Run("StructMethodBinding", func(t *testing.T) {
		t.Run("ValueReceiverMethods", func(t *testing.T) {
			calc := Calculator{Name: "MyCalculator"}

			jsAddMethod := createAndRegisterJSFunc(t, ctx, "calcAdd", calc.Add)
			defer jsAddMethod.Free()
			result := must(ctx.Eval(context.Background(), "calcAdd(10, 20)", WithFilename("test.js")))
			defer result.Free()
			assert.Equal(t, int32(30), result.Int32())

			jsMultiplyMethod := createAndRegisterJSFunc(t, ctx, "calcMultiply", calc.Multiply)
			defer jsMultiplyMethod.Free()
			result2 := must(ctx.Eval(context.Background(), "calcMultiply(3.5, 2.0)", WithFilename("test.js")))
			defer result2.Free()
			assert.Equal(t, float64(7), result2.Float64())

			jsSumMethod := createAndRegisterJSFunc(t, ctx, "calcSum", calc.Sum)
			defer jsSumMethod.Free()
			result3 := must(ctx.Eval(context.Background(), "calcSum(1, 2, 3)", WithFilename("test.js")))
			defer result3.Free()
			assert.Equal(t, int32(6), result3.Int32())
		})

		t.Run("PointerReceiverMethods", func(t *testing.T) {
			calc := &Calculator{Name: "TestCalc"}

			jsSetNameMethod := createAndRegisterJSFunc(t, ctx, "setName", calc.SetName)
			defer jsSetNameMethod.Free()

			result := must(ctx.Eval(context.Background(), `setName("NewName")`, WithFilename("test.js")))
			defer result.Free()
			assert.True(t, result.IsUndefined() || result.IsNull())
			assert.Equal(t, "NewName", calc.Name)

			_, err := ctx.Eval(context.Background(), `setName("")`, WithFilename("test.js"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "name cannot be empty")
		})
	})
}

type FieldsInner struct {
	Shared string
	Inner  string `json:"inner"`
}

type FieldsOther struct {
	Shared string
	Other  string
}

type fieldsLabel string

type FieldsTagged struct {
	Tagged string
}

type FieldsSelf struct {
	*FieldsSelf

	Name string
}

type fieldsOuter struct {
	FieldsInner
	*FieldsOther
	fieldsLabel
	FieldsTagged `json:"tagged"`

	Name    string `json:"name,omitempty"`
	Skipped string `json:"-"`
	private string
}

func fieldNames(t reflect.Type) []string {
	var names []string
	for _, f := range structFieldsOf(t).list {
		names = append(names, f.name)
	}

	return names
}

func fieldNamed(t reflect.Type, name string) structField {
	fields := structFieldsOf(t)

	return fields.list[fields.byName[name]]
}

func TestStructFieldsOf(t *testing.T) {
	t.Run("promotion and tags", func(t *testing.T) {
		// Shared is promoted from FieldsInner, the first at its depth.
		// Unexported embedded fields are skipped, and tagged embedded
		// structs are promoted.
		assert.Equal(t,
			[]string{"Shared", "inner", "Other", "Tagged", "name"},
			fieldNames(reflect.TypeFor[fieldsOuter]()),
		)

		field := fieldNamed(reflect.TypeFor[fieldsOuter](), "Shared")
		assert.Equal(t, []int{0, 0}, field.index)
	})

	t.Run("shallower field wins", func(t *testing.T) {
		type outer struct {
			FieldsInner

			Shared int
		}

		field := fieldNamed(reflect.TypeFor[outer](), "Shared")
		assert.Equal(t, []int{1}, field.index)
	})

	t.Run("self embedding terminates", func(t *testing.T) {
		assert.Equal(t, []string{"Name"}, fieldNames(reflect.TypeFor[FieldsSelf]()))
	})

	t.Run("concurrent use", func(t *testing.T) {
		type fresh struct {
			FieldsInner

			A, B int
		}

		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				assert.Len(t, structFieldsOf(reflect.TypeFor[fresh]()).list, 4)
			})
		}
		wg.Wait()
	})
}

func TestStructFieldsRoundTrip(t *testing.T) {
	rt := must(New())
	defer rt.Close()

	in := fieldsOuter{
		FieldsInner: FieldsInner{Shared: "s", Inner: "i"},
		Name:        "n",
		Skipped:     "x",
	}

	val := must(rt.ToValue(in))
	defer val.Free()

	keys := must(val.Keys())
	assert.Equal(t, []string{"Shared", "inner", "Tagged", "name"}, keys, "nil embedded pointer fields are skipped")

	out, err := val.As[fieldsOuter]()
	require.NoError(t, err)
	assert.Equal(t, fieldsOuter{FieldsInner: in.FieldsInner, Name: "n"}, out)

	obj := must(rt.Eval(context.Background(), `({Shared: "s", inner: "i", Other: "o", name: "n"})`, WithFilename("obj.js")))
	defer obj.Free()

	out, err = obj.As[fieldsOuter]()
	require.NoError(t, err)
	require.NotNil(t, out.FieldsOther, "embedded pointer is allocated for its fields")
	assert.Equal(t, "o", out.Other)
	assert.Empty(t, out.FieldsOther.Shared, "Shared goes to the first embedded struct")
}

func TestIsConvertibleToJs(t *testing.T) {
	t.Run("BasicTypes", func(t *testing.T) {
		basicTypes := []struct {
			name     string
			value    any
			expected bool
		}{
			{"int", 42, true},
			{"string", "hello", true},
			{"bool", true, true},
			{"float64", 3.14, true},
			{"[]int", []int{1, 2, 3}, true},
			{"[]unsafe.Pointer", []unsafe.Pointer{}, false},
			{"map[string]int", map[string]int{"key": 1}, true},
			{"map[unsafe.Pointer]string", map[unsafe.Pointer]string{}, false},
			{"map[string]unsafe.Pointer", map[string]unsafe.Pointer{}, false},
			{"chan int", make(chan int), true},
		}

		for _, tt := range basicTypes {
			t.Run(tt.name, func(t *testing.T) {
				err := isConvertibleToJs(reflect.TypeOf(tt.value), make(map[reflect.Type]bool), "test")
				if tt.expected {
					assert.NoError(t, err, "Expected %s to be convertible", tt.name)
				} else {
					assert.Error(t, err, "Expected %s to not be convertible", tt.name)
				}
			})
		}
	})

	t.Run("UnsupportedTypes", func(t *testing.T) {
		t.Run("unsafe_pointer", func(t *testing.T) {
			unsafePtr := unsafe.Pointer(&[]byte{1, 2, 3}[0])
			err := isConvertibleToJs(reflect.TypeOf(unsafePtr), make(map[reflect.Type]bool), "test")
			assert.Error(t, err, "unsafe.Pointer should not be convertible")
			assert.Contains(t, err.Error(), "unsafe.Pointer", "Error should mention unsafe.Pointer")
		})
	})

	t.Run("StructWithFields", func(t *testing.T) {
		t.Run("ExportedFields", func(t *testing.T) {
			type TestStruct struct {
				PublicField  string
				AnotherField int
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct with exported fields should be convertible")
		})

		t.Run("UnexportedFieldsIgnored", func(t *testing.T) {
			type TestStruct struct {
				PublicField  string
				privateField string
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct with unexported fields should be convertible (unexported fields ignored)")
		})

		t.Run("MixedFieldsWithUnsupportedPrivate", func(t *testing.T) {
			type TestStruct struct {
				PublicField  string
				privateField unsafe.Pointer
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct should be convertible when unsupported types are in unexported fields")
		})
	})

	t.Run("StructWithJSONTags", func(t *testing.T) {
		t.Run("JSONOmitTag", func(t *testing.T) {
			type TestStruct struct {
				PublicField  string
				OmittedField unsafe.Pointer `json:"-"`
				AnotherField int
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct should be convertible when unsupported types have json:\"-\" tag")
		})

		t.Run("JSONRenameTag", func(t *testing.T) {
			type TestStruct struct {
				Field            string         `json:"renamed_field"`
				UnsupportedField unsafe.Pointer `json:"-"`
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct should be convertible with JSON rename tags")
		})

		t.Run("UnsupportedFieldWithoutOmitTag", func(t *testing.T) {
			type TestStruct struct {
				PublicField      string
				UnsupportedField unsafe.Pointer
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.Error(t, err, "Struct should not be convertible with exported unsupported fields")
			assert.Contains(t, err.Error(), "TestStruct.UnsupportedField", "Error should mention the problematic field")
		})

		t.Run("ComplexJSONTags", func(t *testing.T) {
			type TestStruct struct {
				Field1         string         `json:"field1,omitempty"`
				Field2         int            `json:"field2"`
				OmittedField   unsafe.Pointer `json:"-"`
				AnotherOmitted unsafe.Pointer `json:"-,"`
			}

			err := isConvertibleToJs(reflect.TypeFor[TestStruct](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct should handle complex JSON tags correctly")
		})
	})

	t.Run("RecursiveTypes", func(t *testing.T) {
		type RecursiveStruct struct {
			Name string
			Self *RecursiveStruct
		}

		err := isConvertibleToJs(reflect.TypeFor[RecursiveStruct](), make(map[reflect.Type]bool), "test")
		assert.NoError(t, err, "Recursive struct should be convertible")
	})

	t.Run("NestedStructs", func(t *testing.T) {
		t.Run("ValidNested", func(t *testing.T) {
			type Inner struct {
				Value int
			}
			type Outer struct {
				Inner Inner
				Name  string
			}

			err := isConvertibleToJs(reflect.TypeFor[Outer](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Nested convertible structs should be convertible")
		})

		t.Run("InvalidNested", func(t *testing.T) {
			type Inner struct {
				BadField unsafe.Pointer
			}
			type Outer struct {
				Inner Inner
				Name  string
			}

			err := isConvertibleToJs(reflect.TypeFor[Outer](), make(map[reflect.Type]bool), "test")
			assert.Error(t, err, "Nested struct with unsupported fields should not be convertible")
		})

		t.Run("NestedWithOmittedField", func(t *testing.T) {
			type Inner struct {
				GoodField string
				BadField  chan int `json:"-"`
			}
			type Outer struct {
				Inner Inner
				Name  string
			}

			err := isConvertibleToJs(reflect.TypeFor[Outer](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Nested struct with omitted unsupported fields should be convertible")
		})

		t.Run("EmbeddedPointerStruct", func(t *testing.T) {
			type Inner struct {
				GoodField string
			}
			type Outer struct {
				*Inner
				Name string
			}

			err := isConvertibleToJs(reflect.TypeFor[Outer](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct with embedded pointer to struct should be convertible")
		})

		t.Run("EmbeddedPointerWithUnsupportedField", func(t *testing.T) {
			type Inner struct {
				BadField unsafe.Pointer
			}
			type Outer struct {
				*Inner
				Name string
			}

			err := isConvertibleToJs(reflect.TypeFor[Outer](), make(map[reflect.Type]bool), "test")
			assert.Error(t, err, "Struct with embedded pointer containing unsupported fields should not be convertible")
		})

		t.Run("EmbeddedPointerWithOmittedField", func(t *testing.T) {
			type Inner struct {
				GoodField string
				BadField  chan int `json:"-"`
			}
			type Outer struct {
				*Inner
				Name string
			}

			err := isConvertibleToJs(reflect.TypeFor[Outer](), make(map[reflect.Type]bool), "test")
			assert.NoError(t, err, "Struct with embedded pointer containing omitted unsupported fields should be convertible")
		})
	})

	t.Run("Pointers", func(t *testing.T) {
		type TestStruct struct {
			Field        string
			OmittedField unsafe.Pointer `json:"-"`
		}

		err := isConvertibleToJs(reflect.TypeFor[*TestStruct](), make(map[reflect.Type]bool), "test")
		assert.NoError(t, err, "Pointer to convertible struct should be convertible")
	})
}

func TestGetGoTypeName(t *testing.T) {
	// Test input handling - reflect.Type vs value
	assert.Equal(t, "int", goTypeName(reflect.TypeFor[int]()))
	assert.Equal(t, "int", goTypeName(42))

	// Test nil input panics
	assert.Panics(t, func() { goTypeName(nil) })

	// Test pointer branch
	var intPtr *int
	assert.Equal(t, "*int", goTypeName(intPtr))

	// Test slice branch
	var intSlice []int
	assert.Equal(t, "[]int", goTypeName(intSlice))

	// Test array branch
	var intArray [5]int
	assert.Equal(t, "[5]int", goTypeName(intArray))

	// Test map branch
	var stringIntMap map[string]int
	assert.Equal(t, "map[string]int", goTypeName(stringIntMap))

	// Test channel branch
	var intChan chan int
	assert.Equal(t, "chan int", goTypeName(intChan))

	// Test function branch
	var simpleFunc func()
	assert.Equal(t, "func()", goTypeName(simpleFunc))

	// Test default case (basic types)
	assert.Equal(t, "string", goTypeName("hello"))
	assert.Equal(t, "bool", goTypeName(true))
	assert.Equal(t, "float64", goTypeName(3.14))

	var goFunc func(int, ...int) (int, error)
	assert.Equal(t, "func(int, ...int) (int, error)", goTypeName(goFunc))
}

// Tests of the bridge between Go and the C helpers: scratch buffers,
// results larger than the output buffers, and Go values referenced from
// JavaScript.

func TestRepeatedNestedConversion(t *testing.T) {
	// Converting objects used to release the property list of
	// JS_GetOwnPropertyNames with free instead of js_free, corrupting the
	// QuickJS heap after a few dozen conversions.
	type child struct {
		ID int `json:"id"`
	}

	type parent struct {
		Tags  []string `json:"tags"`
		Child *child
	}

	rt, _ := setupRuntime(t)
	obj := must(rt.Eval(context.Background(), `({tags: ["a", "b"], Child: {id: 2}})`, WithFilename("o.js")))
	defer obj.Free()

	for range 500 {
		got, err := obj.As[parent]()
		require.NoError(t, err)
		require.Equal(t, parent{Tags: []string{"a", "b"}, Child: &child{ID: 2}}, got)
	}
}

func TestLargeResults(t *testing.T) {
	rt, _ := setupRuntime(t)
	bg := context.Background()

	t.Run("String", func(t *testing.T) {
		big := strings.Repeat("é", 3*outBufSize)
		s := rt.NewString(big)
		defer s.Free()
		assert.Equal(t, big, s.String())

		json, err := s.MarshalJSON()
		require.NoError(t, err)
		assert.Equal(t, `"`+big+`"`, string(json))
	})

	t.Run("ArrayBuffer", func(t *testing.T) {
		data := make([]byte, 3*outBufSize)
		for i := range data {
			data[i] = byte(i)
		}

		buf := rt.NewArrayBuffer(data)
		defer buf.Free()
		assert.Equal(t, data, must(buf.Bytes()))
	})

	t.Run("ManyKeys", func(t *testing.T) {
		obj := must(rt.Eval(bg, `const o = {}; for (let i = 0; i < 3000; i++) o["k" + i] = i; o`, WithFilename("keys.js")))
		defer obj.Free()

		keys := must(obj.Keys())
		require.Len(t, keys, 3000)
		assert.Equal(t, "k2999", keys[2999])

		m := must(obj.As[map[string]int]())
		assert.Len(t, m, 3000)
		assert.Equal(t, 1234, m["k1234"])
	})

	t.Run("NameLargerThanScratch", func(t *testing.T) {
		name := strings.Repeat("n", 2*scratchSize)
		obj := rt.NewObject()
		defer obj.Free()

		require.NoError(t, obj.Set(name, rt.NewInt32(7)))
		assert.Equal(t, int32(7), must(obj.Get(name)).Int32())
		assert.True(t, must(obj.Has(name)))
		assert.Equal(t, uint32(0), rt.scratch.top, "the scratch stack is released")
	})

	t.Run("EmbeddedNUL", func(t *testing.T) {
		s := rt.NewString("a\x00b")
		defer s.Free()
		assert.Equal(t, int64(3), must(s.Get("length")).Int64())
		assert.Equal(t, "a\x00b", s.String())
	})
}

func TestMemoryView(t *testing.T) {
	rt, _ := setupRuntime(t)
	size := rt.mem.Size()

	_, ok := rt.mem.view(size-8, 8)
	assert.True(t, ok)
	_, ok = rt.mem.view(size-8, 9)
	assert.False(t, ok)
	assert.Panics(t, func() { rt.view(size, 1) })
}

func TestScratchNesting(t *testing.T) {
	rt, _ := setupRuntime(t)

	// The getter runs while the property name is still in the scratch
	// stack, and calls back into Go, which allocates above it.
	noErr(rt.SetFunc("inner", func(call *FunctionCall) (*Value, error) {
		obj := call.Arg(0)
		v, err := obj.Get("plain-property-with-a-long-name")
		if err != nil {
			return nil, err
		}
		defer v.Free()

		return call.Runtime().NewString(v.String() + "!"), nil
	}))

	obj := must(rt.Eval(context.Background(), `({
		"plain-property-with-a-long-name": "value",
		get "getter-property-with-a-long-name"() { return inner(this) },
	})`, WithFilename("o.js"),
	))
	defer obj.Free()

	for range 3 {
		v := must(obj.Get("getter-property-with-a-long-name"))
		assert.Equal(t, "value!", v.String())
		v.Free()
	}

	assert.Equal(t, uint32(0), rt.scratch.top)
}

func TestGoReferences(t *testing.T) {
	bg := context.Background()

	t.Run("ReleasedWhenCollected", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		base := rt.registry.Len()

		for range 100 {
			rt.NewFunction(func(*FunctionCall) (*Value, error) { return nil, nil }).Free()
			rt.NewProxyValue(struct{}{}).Free()
		}

		assert.Equal(t, base, rt.registry.Len(), "unreferenced Go values are released")

		noErr(rt.SetFunc("keep", func(*FunctionCall) (*Value, error) { return nil, nil }))
		must(rt.Eval(bg, "gc()", WithFilename("gc.js"))).Free()
		assert.Equal(t, base+1, rt.registry.Len(), "referenced Go values are kept")
	})

	t.Run("ProxyValuesCannotBeForged", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		secret := &struct{ Token string }{"secret"}
		pv := rt.NewProxyValue(secret)
		defer pv.Free()

		forged := must(rt.Eval(bg, `typeof QJS_PROXY_VALUE`, WithFilename("forge.js")))
		defer forged.Free()
		assert.Equal(t, "undefined", forged.String())

		fake := must(rt.Eval(bg, `({proxyId: 1})`, WithFilename("fake.js")))
		defer fake.Free()
		got, err := fake.As[any]()
		require.NoError(t, err)
		assert.IsType(t, map[string]any{}, got, "a look-alike object is a plain object")

		assert.Same(t, secret, must(pv.As[any]()))
	})

	t.Run("FunctionName", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetFunc("hello", func(*FunctionCall) (*Value, error) { return nil, nil }))
		name := must(rt.Eval(bg, `hello.name`, WithFilename("name.js")))
		defer name.Free()
		assert.Equal(t, "hello", name.String())
	})

	t.Run("AsyncRejection", func(t *testing.T) {
		rt, _ := setupRuntime(t)
		noErr(rt.SetAsyncFunc("fail", func(*FunctionCall) (*Value, error) {
			return nil, &Error{Name: "RangeError", Message: "too far"}
		}))
		v := must(rt.Eval(bg, `fail().catch(e => e instanceof RangeError && e.message)`, WithFilename("async.js")))
		defer v.Free()
		assert.Equal(t, "too far", v.String())
	})
}

func TestNumbersBoxedInGo(t *testing.T) {
	rt, _ := setupRuntime(t)
	must(rt.Eval(context.Background(), `globalThis.same = (a, b) => Object.is(a, b)`, WithFilename("is.js"))).Free()

	same := must(rt.Get("same"))
	defer same.Free()

	cases := map[string]*Value{
		"0":                      rt.NewInt64(0),
		"-0":                     rt.NewFloat64(math.Copysign(0, -1)),
		"NaN":                    rt.NewFloat64(math.NaN()),
		"Infinity":               rt.NewFloat64(math.Inf(1)),
		"-Infinity":              rt.NewFloat64(math.Inf(-1)),
		"2147483647":             rt.NewInt64(math.MaxInt32),
		"2147483648":             rt.NewInt64(math.MaxInt32 + 1),
		"-2147483649":            rt.NewInt64(math.MinInt32 - 1),
		"4294967295":             rt.NewUint32(math.MaxUint32),
		"9007199254740993":       rt.NewInt64(1<<53 + 1),
		"1.5":                    rt.NewFloat64(1.5),
		"5e-324":                 rt.NewFloat64(math.SmallestNonzeroFloat64),
		"1.7976931348623157e308": rt.NewFloat64(math.MaxFloat64),
	}
	for code, v := range cases {
		want := must(rt.Eval(context.Background(), code, WithFilename("n.js")))
		got := must(same.Call(context.Background(), nil, v, want))
		assert.True(t, got.Bool(), code)
		v.Free()
		want.Free()
		got.Free()
	}
}

type nonComparableTestMapper struct {
	prefix []string
}

func (m nonComparableTestMapper) FieldName(_ reflect.Type, f reflect.StructField) string {
	if !f.IsExported() {
		return ""
	}

	if len(m.prefix) > 0 {
		return m.prefix[0] + f.Name
	}

	return f.Name
}

func (m nonComparableTestMapper) MethodName(_ reflect.Type, method reflect.Method) string {
	if len(m.prefix) > 0 {
		return m.prefix[0] + method.Name
	}

	return method.Name
}

type structErrorImpl struct {
	Msg string
}

func (e structErrorImpl) Error() string { return e.Msg }

func TestStructPlanCacheAndNestedConversion(t *testing.T) {
	type innerItem struct {
		SKU   string  `json:"sku"`
		Price float64 `json:"price"`
		Qty   int     `json:"qty"`
	}

	type orderDoc struct {
		ID       int             `json:"id"`
		Customer string          `json:"customer"`
		Pending  bool            `json:"pending"`
		Items    []innerItem     `json:"items"`
		Meta     map[string]any  `json:"meta"`
		Err      structErrorImpl `json:"err"`
	}

	t.Run("NestedStructAndErrorFieldWithLeakCheck", func(t *testing.T) {
		rt := must(New(WithLeakCheck()))
		defer func() { require.NoError(t, rt.Close()) }()

		in := orderDoc{
			ID:       7,
			Customer: "alice",
			Pending:  true,
			Items:    []innerItem{{SKU: "A-1", Price: 2.5, Qty: 4}},
			Meta:     map[string]any{"tags": []string{"vip", "fast"}, "nums": []int{1, 2}},
			Err:      structErrorImpl{Msg: "boom"},
		}
		require.NoError(t, rt.Set("doc", in))

		res := must(rt.Eval(context.Background(), `({
			id: doc.id,
			customer: doc.customer,
			pending: doc.pending,
			total: doc.items[0].price * doc.items[0].qty,
			tag0: doc.meta.tags[0],
			num1: doc.meta.nums[1],
			errIsError: doc.err instanceof Error,
			errMsg: doc.err.message,
		})`, WithFilename("plan.js")))
		defer res.Free()

		out := must(res.As[map[string]any]())
		assert.Equal(t, int64(7), out["id"])
		assert.Equal(t, "alice", out["customer"])
		assert.Equal(t, true, out["pending"])
		assert.Equal(t, int64(10), out["total"])
		assert.Equal(t, "vip", out["tag0"])
		assert.Equal(t, int64(2), out["num1"])
		assert.Equal(t, true, out["errIsError"])
		assert.Equal(t, "boom", out["errMsg"])
	})

	t.Run("NonComparableMapperWorksUncached", func(t *testing.T) {
		mapper := nonComparableTestMapper{prefix: []string{"x_"}}
		rt := must(New(WithFieldNameMapper(mapper), WithLeakCheck()))
		defer func() { require.NoError(t, rt.Close()) }()

		s := StructWithMethods{Value: 9}
		require.NoError(t, rt.Set("s", s))

		got := must(rt.Eval(context.Background(), `s.x_Value + ":" + s.x_GetDoubleValue()`, WithFilename("nc.js")))
		defer got.Free()
		assert.Equal(t, "9:18", got.String())
	})

	t.Run("ConcurrentPlanCacheRaceSafe", func(t *testing.T) {
		var wg sync.WaitGroup
		mappers := []FieldNameMapper{
			nil,
			TagFieldNameMapper("json", true),
			UncapFieldNameMapper(),
			nonComparableTestMapper{prefix: []string{"p_"}},
		}

		for g := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()

				mapper := mappers[id%len(mappers)]
				for range 50 {
					plan := structPlanFor(reflect.TypeFor[orderDoc](), mapper)
					assert.NotNil(t, plan)
					assert.NotEmpty(t, plan.fields.list)

					ptrPlan := structPlanFor(reflect.TypeFor[*StructWithPointerMethods](), mapper)
					assert.NotNil(t, ptrPlan)
					assert.NotEmpty(t, ptrPlan.methods)
				}
			}(g)
		}

		wg.Wait()
	})
}

func TestFastFuncExpandedSignatures(t *testing.T) {
	rt := must(New(WithLeakCheck()))
	defer func() { require.NoError(t, rt.Close()) }()

	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "tok")

	var sideInt int
	var sideStr string
	var sideBool bool
	var sideI64 int64
	var sideF64 float64
	boom := errors.New("boom")

	funcs := map[string]any{
		"zeroIntErr":    func() (int, error) { return 41, nil },
		"zeroIntErrBad": func() (int, error) { return 0, boom },
		"zeroI32":       func() int32 { return -5 },
		"zeroI64":       func() int64 { return 1 << 40 },
		"zeroI64Err":    func() (int64, error) { return 99, nil },
		"zeroStrErr":    func() (string, error) { return "ok", nil },
		"zeroBoolErr":   func() (bool, error) { return true, nil },
		"zeroF64Err":    func() (float64, error) { return 3.5, nil },
		"setInt":        func(a int) { sideInt = a },
		"intErr": func(a int) error {
			if a < 0 {
				return boom
			}
			return nil
		},
		"intIntErr": func(a int) (int, error) { return a + 1, nil },
		"intBool":   func(a int) bool { return a > 0 },
		"intStr":    func(a int) string { return fmt.Sprintf("#%d", a) },
		"int2Void":  func(a, b int) { sideInt = a + b },
		"int2Err": func(a, b int) error {
			if a == b {
				return boom
			}
			return nil
		},
		"int2Bool":   func(a, b int) bool { return a < b },
		"i32Add":     func(a, b int32) int32 { return a + b },
		"i32Neg":     func(a int32) int32 { return -a },
		"i64Void":    func(a int64) { sideI64 = a },
		"i64Inc":     func(a int64) int64 { return a + 1 },
		"i64IncErr":  func(a int64) (int64, error) { return a + 2, nil },
		"i64AddErr":  func(a, b int64) (int64, error) { return a + b, nil },
		"f64Void":    func(a float64) { sideF64 = a },
		"f64Half":    func(a float64) float64 { return a / 2 },
		"f64HalfErr": func(a float64) (float64, error) { return a / 2, nil },
		"f64AddErr":  func(a, b float64) (float64, error) { return a + b, nil },
		"boolVoid":   func(a bool) { sideBool = a },
		"boolNot":    func(a bool) bool { return !a },
		"boolErr": func(a bool) error {
			if !a {
				return boom
			}
			return nil
		},
		"strVoid": func(s string) { sideStr = s },
		"strErr": func(s string) error {
			if s == "" {
				return boom
			}
			return nil
		},
		"strBool":   func(s string) bool { return len(s) > 2 },
		"strLen":    func(s string) int { return len(s) },
		"strLenErr": func(s string) (int, error) { return len(s), nil },
		"str2Void":  func(a, b string) { sideStr = a + b },
		"str2Err": func(a, b string) error {
			if a == b {
				return boom
			}
			return nil
		},
		"str2JoinErr": func(a, b string) (string, error) { return a + "-" + b, nil },
		"str2Eq":      func(a, b string) bool { return a == b },
		"ctxErr": func(c context.Context) error {
			if c.Value(ctxKey{}) != "tok" {
				return boom
			}
			return nil
		},
		"ctxStr":    func(c context.Context) (string, error) { return c.Value(ctxKey{}).(string), nil },
		"ctxInt":    func(c context.Context) (int, error) { return len(c.Value(ctxKey{}).(string)), nil },
		"ctxInt1":   func(c context.Context, a int) (int, error) { return a + len(c.Value(ctxKey{}).(string)), nil },
		"ctxInt2":   func(c context.Context, a, b int) (int, error) { return a + b, nil },
		"ctxI64":    func(c context.Context, a, b int64) (int64, error) { return a * b, nil },
		"ctxF64":    func(c context.Context, a, b float64) (float64, error) { return a + b, nil },
		"ctxStrErr": func(c context.Context, s string) error { sideStr = s + ":" + c.Value(ctxKey{}).(string); return nil },
		"ctxStr2": func(c context.Context, a, b string) (string, error) {
			return a + ":" + b + ":" + c.Value(ctxKey{}).(string), nil
		},
		"typedNil":      (func(int32, int32) int32)(nil),
		"typedNilCtx":   (func(context.Context, int, int) (int, error))(nil),
		"generic3":      func(a, b, c int) (int, string) { return a + b + c, "sum" },
		"genericStruct": func(name string) SimpleStruct { return SimpleStruct{Name: name, Age: 21} },
	}

	for name, fn := range funcs {
		require.NoError(t, rt.Set(name, fn), name)
	}

	v := must(rt.Eval(ctx, `(() => {
		setInt(11);
		int2Void(3, 4);
		i64Void(123);
		f64Void(2.25);
		boolVoid(true);
		strVoid("hi");
		str2Void("ab", "cd");
		ctxStrErr("x");
		return {
			zInt: zeroIntErr(),
			zI32: zeroI32(),
			zI64: zeroI64(),
			zI64E: zeroI64Err(),
			zStr: zeroStrErr(),
			zBool: zeroBoolErr(),
			zF64: zeroF64Err(),
			int1: intIntErr(5),
			intB: intBool(5),
			intS: intStr(5),
			int2B: int2Bool(1, 2),
			i32A: i32Add(10, 20),
			i32N: i32Neg(7),
			i64I: i64Inc(10),
			i64IE: i64IncErr(10),
			i64AE: i64AddErr(10, 20),
			f64H: f64Half(5),
			f64HE: f64HalfErr(5),
			f64AE: f64AddErr(1.5, 2.25),
			bNot: boolNot(false),
			sB: strBool("abc"),
			sL: strLen("abcd"),
			sLE: strLenErr("ab"),
			s2E: str2JoinErr("a", "b"),
			s2Eq: str2Eq("a", "a"),
			cStr: ctxStr(),
			cInt: ctxInt(),
			cInt1: ctxInt1(7),
			cInt2: ctxInt2(8, 9),
			cI64: ctxI64(6, 7),
			cF64: ctxF64(1.25, 2.5),
			cStr2: ctxStr2("p", "q"),
			nilOk: typedNil === null && typedNilCtx === null,
			g3: generic3(1, 2),
			gS: genericStruct("bob"),
		};
	})()`, WithFilename("fastfuncs.js")))
	defer v.Free()

	out := must(v.As[map[string]any]())
	assert.Equal(t, int64(41), out["zInt"])
	assert.Equal(t, int64(-5), out["zI32"])
	assert.Equal(t, int64(1<<40), out["zI64"])
	assert.Equal(t, int64(99), out["zI64E"])
	assert.Equal(t, "ok", out["zStr"])
	assert.Equal(t, true, out["zBool"])
	assert.Equal(t, 3.5, out["zF64"])
	assert.Equal(t, int64(6), out["int1"])
	assert.Equal(t, true, out["intB"])
	assert.Equal(t, "#5", out["intS"])
	assert.Equal(t, true, out["int2B"])
	assert.Equal(t, int64(30), out["i32A"])
	assert.Equal(t, int64(-7), out["i32N"])
	assert.Equal(t, int64(11), out["i64I"])
	assert.Equal(t, int64(12), out["i64IE"])
	assert.Equal(t, int64(30), out["i64AE"])
	assert.Equal(t, 2.5, out["f64H"])
	assert.Equal(t, 2.5, out["f64HE"])
	assert.Equal(t, 3.75, out["f64AE"])
	assert.Equal(t, true, out["bNot"])
	assert.Equal(t, true, out["sB"])
	assert.Equal(t, int64(4), out["sL"])
	assert.Equal(t, int64(2), out["sLE"])
	assert.Equal(t, "a-b", out["s2E"])
	assert.Equal(t, true, out["s2Eq"])
	assert.Equal(t, "tok", out["cStr"])
	assert.Equal(t, int64(3), out["cInt"])
	assert.Equal(t, int64(10), out["cInt1"])
	assert.Equal(t, int64(17), out["cInt2"])
	assert.Equal(t, int64(42), out["cI64"])
	assert.Equal(t, 3.75, out["cF64"])
	assert.Equal(t, "p:q:tok", out["cStr2"])
	assert.Equal(t, true, out["nilOk"])
	assert.Equal(t, []any{int64(3), "sum"}, out["g3"])
	assert.Equal(t, map[string]any{"Name": "bob", "Age": int64(21)}, out["gS"])

	assert.Equal(t, 7, sideInt)
	assert.Equal(t, int64(123), sideI64)
	assert.Equal(t, 2.25, sideF64)
	assert.True(t, sideBool)
	assert.Equal(t, "x:tok", sideStr)

	_, err := rt.Eval(ctx, `zeroIntErrBad()`, WithFilename("err.js"))
	require.ErrorContains(t, err, "boom")

	_, err = rt.Eval(ctx, `boolErr(false)`, WithFilename("err2.js"))
	require.ErrorContains(t, err, "boom")
}

func BenchmarkStructToJS(b *testing.B) {
	type benchItem struct {
		SKU   string  `json:"sku"`
		Price float64 `json:"price"`
		Qty   int     `json:"qty"`
	}

	type benchOrder struct {
		ID       int         `json:"id"`
		Customer string      `json:"customer"`
		Pending  bool        `json:"pending"`
		Items    []benchItem `json:"items"`
	}

	sample := benchOrder{
		ID: 42, Customer: "alice", Pending: true,
		Items: []benchItem{{"A-1", 9.5, 2}, {"B-2", 20, 1}, {"C-3", 1.25, 8}, {"D-4", 3, 3}},
	}

	rt := must(New())
	defer rt.Close()

	for b.Loop() {
		v, err := rt.ToValue(sample)
		if err != nil {
			b.Fatal(err)
		}

		v.Free()
	}
}

func BenchmarkJSToStruct(b *testing.B) {
	type benchItem struct {
		SKU   string  `json:"sku"`
		Price float64 `json:"price"`
		Qty   int     `json:"qty"`
	}

	type benchOrder struct {
		ID       int         `json:"id"`
		Customer string      `json:"customer"`
		Pending  bool        `json:"pending"`
		Items    []benchItem `json:"items"`
	}

	rt := must(New())
	defer rt.Close()

	obj := must(rt.Eval(context.Background(), `({
		id: 42, customer: "alice", pending: true,
		items: [
			{sku: "A-1", price: 9.5, qty: 2},
			{sku: "B-2", price: 20, qty: 1},
			{sku: "C-3", price: 1.25, qty: 8},
			{sku: "D-4", price: 3, qty: 3},
		]
	})`, WithFilename("bench.js")))
	defer obj.Free()

	for b.Loop() {
		out, err := obj.As[benchOrder]()
		if err != nil {
			b.Fatal(err)
		}

		if out.ID != 42 || len(out.Items) != 4 {
			b.Fatalf("unexpected result: %+v", out)
		}
	}
}

func BenchmarkJSToGoMap(b *testing.B) {
	rt := must(New())
	defer rt.Close()

	obj := must(rt.Eval(context.Background(), `({
		id: 42, customer: "ALICE", total: 58,
		skus: ["A-1", "B-2", "C-3", "D-4"], paid: true
	})`, WithFilename("bench.js")))
	defer obj.Free()

	for b.Loop() {
		out, err := obj.As[map[string]any]()
		if err != nil {
			b.Fatal(err)
		}

		if out["id"] != int64(42) {
			b.Fatalf("unexpected result: %+v", out)
		}
	}
}

func BenchmarkGoCallFastPaths(b *testing.B) {
	ctx := context.Background()

	b.Run("int_add", func(b *testing.B) {
		rt := must(New())
		defer rt.Close()

		require.NoError(b, rt.Set("add", func(a, b int) int { return a + b }))
		run := must(rt.Eval(ctx, `function run() { let s = 0; for (let i = 0; i < 1000; i++) s = add(s, 1); return s }; run`, WithFilename("b.js")))
		defer run.Free()

		for b.Loop() {
			v, err := run.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()
		}
	})

	b.Run("string_echo", func(b *testing.B) {
		rt := must(New())
		defer rt.Close()

		require.NoError(b, rt.Set("echo", func(s string) string { return s }))
		run := must(rt.Eval(ctx, `function run() { let s = "hi"; for (let i = 0; i < 1000; i++) s = echo(s); return s }; run`, WithFilename("b.js")))
		defer run.Free()

		for b.Loop() {
			v, err := run.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()
		}
	})

	b.Run("float64_err", func(b *testing.B) {
		rt := must(New())
		defer rt.Close()

		require.NoError(b, rt.Set("fadd", func(a, b float64) (float64, error) { return a + b, nil }))
		run := must(rt.Eval(ctx, `function run() { let s = 0.5; for (let i = 0; i < 1000; i++) s = fadd(s, 0.25); return s }; run`, WithFilename("b.js")))
		defer run.Free()

		for b.Loop() {
			v, err := run.Call(ctx, nil)
			if err != nil {
				b.Fatal(err)
			}

			v.Free()
		}
	})
}
