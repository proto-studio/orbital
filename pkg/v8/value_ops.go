package v8

/*
#include "v8go.h"
#include <stdlib.h>
*/
import "C"

import (
	"errors"
	"unsafe"
)

// Set sets a property on this value (must be an object).
func (v *Value) Set(key string, val *Value) error {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return ErrDisposed
	}
	if val == nil || val.ptr == nil {
		return ErrInvalidValue
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))

	result := C.v8go_object_set(v.ctx.ptr, v.ptr, cKey, val.ptr)
	if result == 0 {
		return ErrFailedToCreate
	}
	return nil
}

// SetIndex sets an indexed property on this value (must be an array/object).
func (v *Value) SetIndex(idx int, val *Value) error {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return ErrDisposed
	}
	if val == nil || val.ptr == nil {
		return ErrInvalidValue
	}

	result := C.v8go_object_set_idx(v.ctx.ptr, v.ptr, C.int(idx), val.ptr)
	if result == 0 {
		return ErrFailedToCreate
	}
	return nil
}

// Get gets a property from this value (must be an object).
func (v *Value) Get(key string) (*Value, error) {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return nil, ErrDisposed
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))

	ptr := C.v8go_object_get(v.ctx.ptr, v.ptr, cKey)
	if ptr == nil {
		return nil, nil
	}
	return newValue(ptr, v.ctx), nil
}

// GetIndex gets an indexed property from this value (must be an array/object).
func (v *Value) GetIndex(idx int) (*Value, error) {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return nil, ErrDisposed
	}

	ptr := C.v8go_object_get_idx(v.ctx.ptr, v.ptr, C.int(idx))
	if ptr == nil {
		return nil, nil
	}
	return newValue(ptr, v.ctx), nil
}

// Has checks if a property exists on this value (must be an object).
func (v *Value) Has(key string) bool {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return false
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))

	return C.v8go_object_has(v.ctx.ptr, v.ptr, cKey) != 0
}

// Delete deletes a property from this value (must be an object).
func (v *Value) Delete(key string) bool {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return false
	}

	cKey := C.CString(key)
	defer C.free(unsafe.Pointer(cKey))

	return C.v8go_object_delete(v.ctx.ptr, v.ptr, cKey) != 0
}

// GetPropertyNames returns an array of the object's own enumerable property names.
func (v *Value) GetPropertyNames() (*Value, error) {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return nil, ErrDisposed
	}

	ptr := C.v8go_object_get_property_names(v.ctx.ptr, v.ptr)
	if ptr == nil {
		return nil, nil
	}
	return newValue(ptr, v.ctx), nil
}

// GetOwnNonIndexKeys returns an array of the object's own enumerable keys other than array
// indices: its string keys, then its symbols. Unlike Object.keys, it doesn't walk an array's
// elements to skip them.
func (v *Value) GetOwnNonIndexKeys() (*Value, error) {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return nil, ErrDisposed
	}

	ptr := C.v8go_object_get_own_non_index_keys(v.ctx.ptr, v.ptr)
	if ptr == nil {
		return nil, nil
	}
	return newValue(ptr, v.ctx), nil
}

// OwnNonIndexKeysFunction returns a JavaScript function that answers GetOwnNonIndexKeys for
// its argument. It runs natively, so calling it from JavaScript keeps nothing alive in Go.
func (c *Context) OwnNonIndexKeysFunction() (*Value, error) {
	if c.ptr == nil {
		return nil, ErrDisposed
	}
	ptr := C.v8go_own_non_index_keys_function(c.ptr)
	if ptr == nil {
		return nil, errors.New("v8: could not make the own non-index keys function")
	}
	return newValue(ptr, c), nil
}

// ConstructorNameFunction returns a JavaScript function that answers V8's name for its
// argument's constructor, as Node's internalGetConstructorName does, or undefined for anything
// but an object. Unlike the constructor property, it knows how the object was made.
func (c *Context) ConstructorNameFunction() (*Value, error) {
	if c.ptr == nil {
		return nil, ErrDisposed
	}
	ptr := C.v8go_constructor_name_function(c.ptr)
	if ptr == nil {
		return nil, errors.New("v8: could not make the constructor name function")
	}
	return newValue(ptr, c), nil
}

// ProxyTargetFunction returns a JavaScript function that answers its argument's target when
// that's a proxy (following proxies of proxies, and null for a revoked one), or undefined for
// anything else, without running any of the proxy's traps.
func (c *Context) ProxyTargetFunction() (*Value, error) {
	if c.ptr == nil {
		return nil, ErrDisposed
	}
	ptr := C.v8go_proxy_target_function(c.ptr)
	if ptr == nil {
		return nil, errors.New("v8: could not make the proxy target function")
	}
	return newValue(ptr, c), nil
}

// DecodeUTF8Function returns a new JavaScript function of c that answers the string the UTF-8
// in its argument encodes, with U+FFFD for malformed sequences, as Node decodes them. The
// argument is an ArrayBuffer, a SharedArrayBuffer or a view of either; for anything else it
// answers undefined. It throws an error with code ERR_STRING_TOO_LONG for a string longer than
// V8 allows, and a RangeError when there's no memory for the copy it makes of shared bytes.
func (c *Context) DecodeUTF8Function() (*Value, error) {
	if c.ptr == nil {
		return nil, ErrDisposed
	}
	ptr := C.v8go_decode_utf8_function(c.ptr)
	if ptr == nil {
		return nil, errors.New("v8: could not make the UTF-8 decoding function")
	}
	return newValue(ptr, c), nil
}

// ProxyTarget reports whether v is a proxy and, if so, returns its target, following proxies of
// proxies; a revoked proxy's target is null. No trap runs.
func (v *Value) ProxyTarget() (*Value, bool) {
	if v == nil || v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return nil, false
	}
	var isProxy C.int
	ptr := C.v8go_value_proxy_target(v.ctx.ptr, v.ptr, &isProxy)
	if isProxy == 0 || ptr == nil {
		return nil, false
	}
	return newValue(ptr, v.ctx), true
}

// Release frees the native handle behind v, which must not be used afterwards. Values Go reads
// many times over, like one GetOwnNonIndexKeys result per array printed, are released once read
// so they don't accumulate.
func (v *Value) Release() {
	if v == nil || v.ptr == nil {
		return
	}
	C.v8go_value_release(v.ptr)
	v.ptr = nil
}

// IsObject returns true if the value is an object.
func (v *Value) IsObject() bool {
	if v.ptr == nil {
		return false
	}
	return C.v8go_value_is_object(v.ptr) != 0
}

// IsArray returns true if the value is an array.
func (v *Value) IsArray() bool {
	if v.ptr == nil {
		return false
	}
	return C.v8go_value_is_array(v.ptr) != 0
}

// IsFunction returns true if the value is a function.
func (v *Value) IsFunction() bool {
	if v.ptr == nil {
		return false
	}
	return C.v8go_value_is_function(v.ptr) != 0
}

// ArrayLength returns the length of the array.
func (v *Value) ArrayLength() int {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return 0
	}
	return int(C.v8go_array_length(v.ctx.ptr, v.ptr))
}

// Integer returns the integer value.
func (v *Value) Integer() int64 {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return 0
	}
	return int64(C.v8go_value_to_integer(v.ctx.ptr, v.ptr))
}

// Call calls this value as a function. When it throws, the error is a *JSError with the
// message; see CallKeepingThrown for the value thrown.
func (v *Value) Call(recv *Value, args ...*Value) (*Value, error) {
	return v.call(false, recv, args)
}

// CallKeepingThrown is Call, but when the function throws, the *JSError also holds the value
// thrown (JSError.Value), for the caller to throw again with Context.ThrowValue. The caller
// owns that handle and releases it once done.
func (v *Value) CallKeepingThrown(recv *Value, args ...*Value) (*Value, error) {
	return v.call(true, recv, args)
}

func (v *Value) call(keepThrown bool, recv *Value, args []*Value) (*Value, error) {
	if v.ptr == nil || v.ctx == nil || v.ctx.ptr == nil {
		return nil, ErrDisposed
	}

	argc := len(args)
	var argvPtr unsafe.Pointer

	if argc > 0 {
		argvSlice := make([]unsafe.Pointer, argc)
		for i, arg := range args {
			if arg != nil {
				argvSlice[i] = arg.ptr
			}
		}
		argvPtr = unsafe.Pointer(&argvSlice[0])
	}

	var recvPtr unsafe.Pointer
	if recv != nil {
		recvPtr = recv.ptr
	}

	var errMsg *C.char
	var thrown unsafe.Pointer
	var thrownOut *unsafe.Pointer
	if keepThrown {
		thrownOut = &thrown
	}
	result := C.v8go_function_call(v.ctx.ptr, v.ptr, recvPtr, C.int(argc), (*unsafe.Pointer)(argvPtr), &errMsg, thrownOut)

	if errMsg != nil {
		err := C.GoString(errMsg)
		C.free(unsafe.Pointer(errMsg))
		jsErr := &JSError{Message: err}
		if thrown != nil {
			jsErr.Value = &Value{ptr: thrown, ctx: v.ctx}
		}
		return nil, jsErr
	}

	// Empty result with no captured exception == terminated/interrupted
	// execution. Report it rather than returning a silent nil (see
	// ErrExecutionTerminated).
	if result == nil {
		return nil, ErrExecutionTerminated
	}

	return newValue(result, v.ctx), nil
}
