package waylingo

// #include <waylingo.h>
import "C"

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"runtime/cgo"
	"sync/atomic"
	"unsafe"
)

// This is needed, because as of go 1.24
// type RustBuffer C.RustBuffer cannot have methods,
// RustBuffer is treated as non-local type
type GoRustBuffer struct {
	inner C.RustBuffer
}

type RustBufferI interface {
	AsReader() *bytes.Reader
	Free()
	ToGoBytes() []byte
	Data() unsafe.Pointer
	Len() uint64
	Capacity() uint64
}

// C.RustBuffer fields exposed as an interface so they can be accessed in different Go packages.
// See https://github.com/golang/go/issues/13467
type ExternalCRustBuffer interface {
	Data() unsafe.Pointer
	Len() uint64
	Capacity() uint64
}

func RustBufferFromC(b C.RustBuffer) ExternalCRustBuffer {
	return GoRustBuffer{
		inner: b,
	}
}

func CFromRustBuffer(b ExternalCRustBuffer) C.RustBuffer {
	return C.RustBuffer{
		capacity: C.uint64_t(b.Capacity()),
		len:      C.uint64_t(b.Len()),
		data:     (*C.uchar)(b.Data()),
	}
}

func RustBufferFromExternal(b ExternalCRustBuffer) GoRustBuffer {
	return GoRustBuffer{
		inner: C.RustBuffer{
			capacity: C.uint64_t(b.Capacity()),
			len:      C.uint64_t(b.Len()),
			data:     (*C.uchar)(b.Data()),
		},
	}
}

func (cb GoRustBuffer) Capacity() uint64 {
	return uint64(cb.inner.capacity)
}

func (cb GoRustBuffer) Len() uint64 {
	return uint64(cb.inner.len)
}

func (cb GoRustBuffer) Data() unsafe.Pointer {
	return unsafe.Pointer(cb.inner.data)
}

func (cb GoRustBuffer) AsReader() *bytes.Reader {
	b := unsafe.Slice((*byte)(cb.inner.data), C.uint64_t(cb.inner.len))
	return bytes.NewReader(b)
}

func (cb GoRustBuffer) Free() {
	rustCall(func(status *C.RustCallStatus) bool {
		C.ffi_waylingo_ffi_rustbuffer_free(cb.inner, status)
		return false
	})
}

func (cb GoRustBuffer) ToGoBytes() []byte {
	return C.GoBytes(unsafe.Pointer(cb.inner.data), C.int(cb.inner.len))
}

func stringToRustBuffer(str string) C.RustBuffer {
	return bytesToRustBuffer([]byte(str))
}

func bytesToRustBuffer(b []byte) C.RustBuffer {
	if len(b) == 0 {
		return C.RustBuffer{}
	}
	// We can pass the pointer along here, as it is pinned
	// for the duration of this call
	foreign := C.ForeignBytes{
		len:  C.int(len(b)),
		data: (*C.uchar)(unsafe.Pointer(&b[0])),
	}

	return rustCall(func(status *C.RustCallStatus) C.RustBuffer {
		return C.ffi_waylingo_ffi_rustbuffer_from_bytes(foreign, status)
	})
}

type BufLifter[GoType any] interface {
	Lift(value RustBufferI) GoType
}

type BufLowerer[GoType any] interface {
	Lower(value GoType) C.RustBuffer
}

type BufReader[GoType any] interface {
	Read(reader io.Reader) GoType
}

type BufWriter[GoType any] interface {
	Write(writer io.Writer, value GoType)
}

func LowerIntoRustBuffer[GoType any](bufWriter BufWriter[GoType], value GoType) C.RustBuffer {
	// This might be not the most efficient way but it does not require knowing allocation size
	// beforehand
	var buffer bytes.Buffer
	bufWriter.Write(&buffer, value)

	bytes, err := io.ReadAll(&buffer)
	if err != nil {
		panic(fmt.Errorf("reading written data: %w", err))
	}
	return bytesToRustBuffer(bytes)
}

func LiftFromRustBuffer[GoType any](bufReader BufReader[GoType], rbuf RustBufferI) GoType {
	defer rbuf.Free()
	reader := rbuf.AsReader()
	item := bufReader.Read(reader)
	if reader.Len() > 0 {
		// TODO: Remove this
		leftover, _ := io.ReadAll(reader)
		panic(fmt.Errorf("Junk remaining in buffer after lifting: %s", string(leftover)))
	}
	return item
}

func rustCallWithError[E any, U any](converter BufReader[E], callback func(*C.RustCallStatus) U) (U, E) {
	var status C.RustCallStatus
	returnValue := callback(&status)
	err := checkCallStatus(converter, status)
	return returnValue, err
}

func checkCallStatus[E any](converter BufReader[E], status C.RustCallStatus) E {
	switch status.code {
	case 0:
		var zero E
		return zero
	case 1:
		return LiftFromRustBuffer(converter, GoRustBuffer{inner: status.errorBuf})
	case 2:
		// when the rust code sees a panic, it tries to construct a rustBuffer
		// with the message.  but if that code panics, then it just sends back
		// an empty buffer.
		if status.errorBuf.len > 0 {
			panic(fmt.Errorf("%s", FfiConverterStringINSTANCE.Lift(GoRustBuffer{inner: status.errorBuf})))
		} else {
			panic(fmt.Errorf("Rust panicked while handling Rust panic"))
		}
	default:
		panic(fmt.Errorf("unknown status code: %d", status.code))
	}
}

func checkCallStatusUnknown(status C.RustCallStatus) error {
	switch status.code {
	case 0:
		return nil
	case 1:
		panic(fmt.Errorf("function not returning an error returned an error"))
	case 2:
		// when the rust code sees a panic, it tries to construct a C.RustBuffer
		// with the message.  but if that code panics, then it just sends back
		// an empty buffer.
		if status.errorBuf.len > 0 {
			panic(fmt.Errorf("%s", FfiConverterStringINSTANCE.Lift(GoRustBuffer{
				inner: status.errorBuf,
			})))
		} else {
			panic(fmt.Errorf("Rust panicked while handling Rust panic"))
		}
	default:
		return fmt.Errorf("unknown status code: %d", status.code)
	}
}

func rustCall[U any](callback func(*C.RustCallStatus) U) U {
	returnValue, err := rustCallWithError[error](nil, callback)
	if err != nil {
		panic(err)
	}
	return returnValue
}

type NativeError interface {
	AsError() error
}

func writeInt8(writer io.Writer, value int8) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeUint8(writer io.Writer, value uint8) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeInt16(writer io.Writer, value int16) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeUint16(writer io.Writer, value uint16) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeInt32(writer io.Writer, value int32) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeUint32(writer io.Writer, value uint32) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeInt64(writer io.Writer, value int64) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeUint64(writer io.Writer, value uint64) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeFloat32(writer io.Writer, value float32) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func writeFloat64(writer io.Writer, value float64) {
	if err := binary.Write(writer, binary.BigEndian, value); err != nil {
		panic(err)
	}
}

func readInt8(reader io.Reader) int8 {
	var result int8
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readUint8(reader io.Reader) uint8 {
	var result uint8
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readInt16(reader io.Reader) int16 {
	var result int16
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readUint16(reader io.Reader) uint16 {
	var result uint16
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readInt32(reader io.Reader) int32 {
	var result int32
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readUint32(reader io.Reader) uint32 {
	var result uint32
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readInt64(reader io.Reader) int64 {
	var result int64
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readUint64(reader io.Reader) uint64 {
	var result uint64
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readFloat32(reader io.Reader) float32 {
	var result float32
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func readFloat64(reader io.Reader) float64 {
	var result float64
	if err := binary.Read(reader, binary.BigEndian, &result); err != nil {
		panic(err)
	}
	return result
}

func init() {

	uniffiCheckChecksums()
}

func uniffiCheckChecksums() {
	// Get the bindings contract version from our ComponentInterface
	bindingsContractVersion := 30
	// Get the scaffolding contract version by calling the into the dylib
	scaffoldingContractVersion := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint32_t {
		return C.ffi_waylingo_ffi_uniffi_contract_version()
	})
	if bindingsContractVersion != int(scaffoldingContractVersion) {
		// If this happens try cleaning and rebuilding your project
		panic("waylingo: UniFFI contract version mismatch")
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_func_version()
		})
		if checksum != 46862 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_func_version: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_func_is_retryable()
		})
		if checksum != 60958 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_func_is_retryable: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_func_needs_user()
		})
		if checksum != 1234 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_func_needs_user: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_method_waylingo_parse()
		})
		if checksum != 47357 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_method_waylingo_parse: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_method_waylingo_parse_blocking()
		})
		if checksum != 44483 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_method_waylingo_parse_blocking: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_method_waylingo_plan()
		})
		if checksum != 2739 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_method_waylingo_plan: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_method_waylingo_plan_blocking()
		})
		if checksum != 11730 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_method_waylingo_plan_blocking: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_method_waylingo_reroute()
		})
		if checksum != 12718 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_method_waylingo_reroute: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_method_waylingo_reroute_blocking()
		})
		if checksum != 52550 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_method_waylingo_reroute_blocking: UniFFI API checksum mismatch")
		}
	}
	{
		checksum := rustCall(func(_uniffiStatus *C.RustCallStatus) C.uint16_t {
			return C.uniffi_waylingo_ffi_checksum_constructor_waylingo_new()
		})
		if checksum != 5857 {
			// If this happens try cleaning and rebuilding your project
			panic("waylingo: uniffi_waylingo_ffi_checksum_constructor_waylingo_new: UniFFI API checksum mismatch")
		}
	}
}

type FfiConverterUint8 struct{}

var FfiConverterUint8INSTANCE = FfiConverterUint8{}

func (FfiConverterUint8) Lower(value uint8) C.uint8_t {
	return C.uint8_t(value)
}

func (FfiConverterUint8) Write(writer io.Writer, value uint8) {
	writeUint8(writer, value)
}

func (FfiConverterUint8) Lift(value C.uint8_t) uint8 {
	return uint8(value)
}

func (FfiConverterUint8) Read(reader io.Reader) uint8 {
	return readUint8(reader)
}

type FfiDestroyerUint8 struct{}

func (FfiDestroyerUint8) Destroy(_ uint8) {}

type FfiConverterUint32 struct{}

var FfiConverterUint32INSTANCE = FfiConverterUint32{}

func (FfiConverterUint32) Lower(value uint32) C.uint32_t {
	return C.uint32_t(value)
}

func (FfiConverterUint32) Write(writer io.Writer, value uint32) {
	writeUint32(writer, value)
}

func (FfiConverterUint32) Lift(value C.uint32_t) uint32 {
	return uint32(value)
}

func (FfiConverterUint32) Read(reader io.Reader) uint32 {
	return readUint32(reader)
}

type FfiDestroyerUint32 struct{}

func (FfiDestroyerUint32) Destroy(_ uint32) {}

type FfiConverterFloat64 struct{}

var FfiConverterFloat64INSTANCE = FfiConverterFloat64{}

func (FfiConverterFloat64) Lower(value float64) C.double {
	return C.double(value)
}

func (FfiConverterFloat64) Write(writer io.Writer, value float64) {
	writeFloat64(writer, value)
}

func (FfiConverterFloat64) Lift(value C.double) float64 {
	return float64(value)
}

func (FfiConverterFloat64) Read(reader io.Reader) float64 {
	return readFloat64(reader)
}

type FfiDestroyerFloat64 struct{}

func (FfiDestroyerFloat64) Destroy(_ float64) {}

type FfiConverterBool struct{}

var FfiConverterBoolINSTANCE = FfiConverterBool{}

func (FfiConverterBool) Lower(value bool) C.int8_t {
	if value {
		return C.int8_t(1)
	}
	return C.int8_t(0)
}

func (FfiConverterBool) Write(writer io.Writer, value bool) {
	if value {
		writeInt8(writer, 1)
	} else {
		writeInt8(writer, 0)
	}
}

func (FfiConverterBool) Lift(value C.int8_t) bool {
	return value != 0
}

func (FfiConverterBool) Read(reader io.Reader) bool {
	return readInt8(reader) != 0
}

type FfiDestroyerBool struct{}

func (FfiDestroyerBool) Destroy(_ bool) {}

type FfiConverterString struct{}

var FfiConverterStringINSTANCE = FfiConverterString{}

func (FfiConverterString) Lift(rb RustBufferI) string {
	defer rb.Free()
	reader := rb.AsReader()
	b, err := io.ReadAll(reader)
	if err != nil {
		panic(fmt.Errorf("reading reader: %w", err))
	}
	return string(b)
}

func (FfiConverterString) Read(reader io.Reader) string {
	length := readInt32(reader)
	buffer := make([]byte, length)
	read_length, err := reader.Read(buffer)
	if err != nil && err != io.EOF {
		panic(err)
	}
	if read_length != int(length) {
		panic(fmt.Errorf("bad read length when reading string, expected %d, read %d", length, read_length))
	}
	return string(buffer)
}

func (FfiConverterString) Lower(value string) C.RustBuffer {
	return stringToRustBuffer(value)
}

func (c FfiConverterString) LowerExternal(value string) ExternalCRustBuffer {
	return RustBufferFromC(stringToRustBuffer(value))
}

func (FfiConverterString) Write(writer io.Writer, value string) {
	if len(value) > math.MaxInt32 {
		panic("String is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	write_length, err := io.WriteString(writer, value)
	if err != nil {
		panic(err)
	}
	if write_length != len(value) {
		panic(fmt.Errorf("bad write length when writing string, expected %d, written %d", len(value), write_length))
	}
}

type FfiDestroyerString struct{}

func (FfiDestroyerString) Destroy(_ string) {}

type FfiConverterBytes struct{}

var FfiConverterBytesINSTANCE = FfiConverterBytes{}

func (c FfiConverterBytes) Lower(value []byte) C.RustBuffer {
	return LowerIntoRustBuffer[[]byte](c, value)
}

func (c FfiConverterBytes) LowerExternal(value []byte) ExternalCRustBuffer {
	return RustBufferFromC(c.Lower(value))
}

func (c FfiConverterBytes) Write(writer io.Writer, value []byte) {
	if len(value) > math.MaxInt32 {
		panic("[]byte is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	write_length, err := writer.Write(value)
	if err != nil {
		panic(err)
	}
	if write_length != len(value) {
		panic(fmt.Errorf("bad write length when writing []byte, expected %d, written %d", len(value), write_length))
	}
}

func (c FfiConverterBytes) Lift(rb RustBufferI) []byte {
	return LiftFromRustBuffer[[]byte](c, rb)
}

func (c FfiConverterBytes) Read(reader io.Reader) []byte {
	length := readInt32(reader)
	buffer := make([]byte, length)
	read_length, err := reader.Read(buffer)
	if err != nil && err != io.EOF {
		panic(err)
	}
	if read_length != int(length) {
		panic(fmt.Errorf("bad read length when reading []byte, expected %d, read %d", length, read_length))
	}
	return buffer
}

type FfiDestroyerBytes struct{}

func (FfiDestroyerBytes) Destroy(_ []byte) {}

// Below is an implementation of synchronization requirements outlined in the link.
// https://github.com/mozilla/uniffi-rs/blob/0dc031132d9493ca812c3af6e7dd60ad2ea95bf0/uniffi_bindgen/src/bindings/kotlin/templates/ObjectRuntime.kt#L31

type FfiObject struct {
	handle        C.uint64_t
	callCounter   atomic.Int64
	cloneFunction func(C.uint64_t, *C.RustCallStatus) C.uint64_t
	freeFunction  func(C.uint64_t, *C.RustCallStatus)
	destroyed     atomic.Bool
}

func newFfiObject(
	handle C.uint64_t,
	cloneFunction func(C.uint64_t, *C.RustCallStatus) C.uint64_t,
	freeFunction func(C.uint64_t, *C.RustCallStatus),
) FfiObject {
	return FfiObject{
		handle:        handle,
		cloneFunction: cloneFunction,
		freeFunction:  freeFunction,
	}
}

func (ffiObject *FfiObject) incrementPointer(debugName string) C.uint64_t {
	for {
		counter := ffiObject.callCounter.Load()
		if counter <= -1 {
			panic(fmt.Errorf("%v object has already been destroyed", debugName))
		}
		if counter == math.MaxInt64 {
			panic(fmt.Errorf("%v object call counter would overflow", debugName))
		}
		if ffiObject.callCounter.CompareAndSwap(counter, counter+1) {
			break
		}
	}

	return rustCall(func(status *C.RustCallStatus) C.uint64_t {
		return ffiObject.cloneFunction(ffiObject.handle, status)
	})
}

func (ffiObject *FfiObject) decrementPointer() {
	if ffiObject.callCounter.Add(-1) == -1 {
		ffiObject.freeRustArcPtr()
	}
}

func (ffiObject *FfiObject) destroy() {
	if ffiObject.destroyed.CompareAndSwap(false, true) {
		if ffiObject.callCounter.Add(-1) == -1 {
			ffiObject.freeRustArcPtr()
		}
	}
}

func (ffiObject *FfiObject) freeRustArcPtr() {
	if ffiObject.handle == 0 {
		return
	}
	rustCall(func(status *C.RustCallStatus) int32 {
		ffiObject.freeFunction(ffiObject.handle, status)
		return 0
	})
}

type WaylingoInterface interface {
	// Run only the LLM step and return the plan, without any map call: to show
	// the end user what was understood before planning, or to test a model. A
	// later `plan` call parses the request again.
	Parse(trip TripInput) (ParseOutput, error)
	// [`Waylingo::parse`] for code without an event loop. Blocks the calling thread:
	// never call it on a UI thread.
	ParseBlocking(trip TripInput) (ParseOutput, error)
	// Plan a trip from the end user's request.
	Plan(trip TripInput) (TripOutput, error)
	// [`Waylingo::plan`] for code without an event loop. Blocks the calling thread
	// for up to `timeout_ms`: never call it on a UI thread.
	PlanBlocking(trip TripInput) (TripOutput, error)
	// Continue a previous result after the end user's choices. `previous_geojson`
	// is a result from this instance (the route line may be removed to save space).
	Reroute(previousGeojson string, choices Choices, requestId *string) (TripOutput, error)
	// [`Waylingo::reroute`] for code without an event loop. Blocks the calling
	// thread: never call it on a UI thread.
	RerouteBlocking(previousGeojson string, choices Choices, requestId *string) (TripOutput, error)
}
type Waylingo struct {
	ffiObject FfiObject
}

// `map_key` is the TomTom or HERE key (or your proxy's token, possibly empty,
// with `map_base_url`). `llm_key` is the LLM provider's key; it may be left out
// for a local server or when the backend has a `base_url` proxy.
// `signing_key`, when set, signs results and makes `reroute` accept only results
// this instance signed: use it on servers that take results back from clients.
//
// Create one instance per process and reuse it; create it after forking.
func NewWaylingo(config WaylingoConfig, mapKey string, llmKey *string, signingKey *[]byte) (*Waylingo, error) {
	_uniffiRV, _uniffiErr := rustCallWithError[*WaylingoError](FfiConverterWaylingoError{}, func(_uniffiStatus *C.RustCallStatus) C.uint64_t {
		return C.uniffi_waylingo_ffi_fn_constructor_waylingo_new(FfiConverterWaylingoConfigINSTANCE.Lower(config), FfiConverterStringINSTANCE.Lower(mapKey), FfiConverterOptionalStringINSTANCE.Lower(llmKey), FfiConverterOptionalBytesINSTANCE.Lower(signingKey), _uniffiStatus)
	})
	if _uniffiErr != nil {
		var _uniffiDefaultValue *Waylingo
		return _uniffiDefaultValue, _uniffiErr
	} else {
		return FfiConverterWaylingoINSTANCE.Lift(_uniffiRV), nil
	}
}

// Run only the LLM step and return the plan, without any map call: to show
// the end user what was understood before planning, or to test a model. A
// later `plan` call parses the request again.
func (_self *Waylingo) Parse(trip TripInput) (ParseOutput, error) {
	_pointer := _self.ffiObject.incrementPointer("*Waylingo")
	defer _self.ffiObject.decrementPointer()
	res, err := uniffiRustCallAsync[*WaylingoError](
		FfiConverterWaylingoErrorINSTANCE,
		// completeFn
		func(handle C.uint64_t, status *C.RustCallStatus) RustBufferI {
			res := C.ffi_waylingo_ffi_rust_future_complete_rust_buffer(handle, status)
			return GoRustBuffer{
				inner: res,
			}
		},
		// liftFn
		func(ffi RustBufferI) ParseOutput {
			return FfiConverterParseOutputINSTANCE.Lift(ffi)
		},
		C.uniffi_waylingo_ffi_fn_method_waylingo_parse(
			_pointer, FfiConverterTripInputINSTANCE.Lower(trip)),
		// pollFn
		func(handle C.uint64_t, continuation C.UniffiRustFutureContinuationCallback, data C.uint64_t) {
			C.ffi_waylingo_ffi_rust_future_poll_rust_buffer(handle, continuation, data)
		},
		// freeFn
		func(handle C.uint64_t) {
			C.ffi_waylingo_ffi_rust_future_free_rust_buffer(handle)
		},
	)

	if err == nil {
		return res, nil
	}

	return res, err
}

// [`Waylingo::parse`] for code without an event loop. Blocks the calling thread:
// never call it on a UI thread.
func (_self *Waylingo) ParseBlocking(trip TripInput) (ParseOutput, error) {
	_pointer := _self.ffiObject.incrementPointer("*Waylingo")
	defer _self.ffiObject.decrementPointer()
	_uniffiRV, _uniffiErr := rustCallWithError[*WaylingoError](FfiConverterWaylingoError{}, func(_uniffiStatus *C.RustCallStatus) RustBufferI {
		return GoRustBuffer{
			inner: C.uniffi_waylingo_ffi_fn_method_waylingo_parse_blocking(
				_pointer, FfiConverterTripInputINSTANCE.Lower(trip), _uniffiStatus),
		}
	})
	if _uniffiErr != nil {
		var _uniffiDefaultValue ParseOutput
		return _uniffiDefaultValue, _uniffiErr
	} else {
		return FfiConverterParseOutputINSTANCE.Lift(_uniffiRV), nil
	}
}

// Plan a trip from the end user's request.
func (_self *Waylingo) Plan(trip TripInput) (TripOutput, error) {
	_pointer := _self.ffiObject.incrementPointer("*Waylingo")
	defer _self.ffiObject.decrementPointer()
	res, err := uniffiRustCallAsync[*WaylingoError](
		FfiConverterWaylingoErrorINSTANCE,
		// completeFn
		func(handle C.uint64_t, status *C.RustCallStatus) RustBufferI {
			res := C.ffi_waylingo_ffi_rust_future_complete_rust_buffer(handle, status)
			return GoRustBuffer{
				inner: res,
			}
		},
		// liftFn
		func(ffi RustBufferI) TripOutput {
			return FfiConverterTripOutputINSTANCE.Lift(ffi)
		},
		C.uniffi_waylingo_ffi_fn_method_waylingo_plan(
			_pointer, FfiConverterTripInputINSTANCE.Lower(trip)),
		// pollFn
		func(handle C.uint64_t, continuation C.UniffiRustFutureContinuationCallback, data C.uint64_t) {
			C.ffi_waylingo_ffi_rust_future_poll_rust_buffer(handle, continuation, data)
		},
		// freeFn
		func(handle C.uint64_t) {
			C.ffi_waylingo_ffi_rust_future_free_rust_buffer(handle)
		},
	)

	if err == nil {
		return res, nil
	}

	return res, err
}

// [`Waylingo::plan`] for code without an event loop. Blocks the calling thread
// for up to `timeout_ms`: never call it on a UI thread.
func (_self *Waylingo) PlanBlocking(trip TripInput) (TripOutput, error) {
	_pointer := _self.ffiObject.incrementPointer("*Waylingo")
	defer _self.ffiObject.decrementPointer()
	_uniffiRV, _uniffiErr := rustCallWithError[*WaylingoError](FfiConverterWaylingoError{}, func(_uniffiStatus *C.RustCallStatus) RustBufferI {
		return GoRustBuffer{
			inner: C.uniffi_waylingo_ffi_fn_method_waylingo_plan_blocking(
				_pointer, FfiConverterTripInputINSTANCE.Lower(trip), _uniffiStatus),
		}
	})
	if _uniffiErr != nil {
		var _uniffiDefaultValue TripOutput
		return _uniffiDefaultValue, _uniffiErr
	} else {
		return FfiConverterTripOutputINSTANCE.Lift(_uniffiRV), nil
	}
}

// Continue a previous result after the end user's choices. `previous_geojson`
// is a result from this instance (the route line may be removed to save space).
func (_self *Waylingo) Reroute(previousGeojson string, choices Choices, requestId *string) (TripOutput, error) {
	_pointer := _self.ffiObject.incrementPointer("*Waylingo")
	defer _self.ffiObject.decrementPointer()
	res, err := uniffiRustCallAsync[*WaylingoError](
		FfiConverterWaylingoErrorINSTANCE,
		// completeFn
		func(handle C.uint64_t, status *C.RustCallStatus) RustBufferI {
			res := C.ffi_waylingo_ffi_rust_future_complete_rust_buffer(handle, status)
			return GoRustBuffer{
				inner: res,
			}
		},
		// liftFn
		func(ffi RustBufferI) TripOutput {
			return FfiConverterTripOutputINSTANCE.Lift(ffi)
		},
		C.uniffi_waylingo_ffi_fn_method_waylingo_reroute(
			_pointer, FfiConverterStringINSTANCE.Lower(previousGeojson), FfiConverterChoicesINSTANCE.Lower(choices), FfiConverterOptionalStringINSTANCE.Lower(requestId)),
		// pollFn
		func(handle C.uint64_t, continuation C.UniffiRustFutureContinuationCallback, data C.uint64_t) {
			C.ffi_waylingo_ffi_rust_future_poll_rust_buffer(handle, continuation, data)
		},
		// freeFn
		func(handle C.uint64_t) {
			C.ffi_waylingo_ffi_rust_future_free_rust_buffer(handle)
		},
	)

	if err == nil {
		return res, nil
	}

	return res, err
}

// [`Waylingo::reroute`] for code without an event loop. Blocks the calling
// thread: never call it on a UI thread.
func (_self *Waylingo) RerouteBlocking(previousGeojson string, choices Choices, requestId *string) (TripOutput, error) {
	_pointer := _self.ffiObject.incrementPointer("*Waylingo")
	defer _self.ffiObject.decrementPointer()
	_uniffiRV, _uniffiErr := rustCallWithError[*WaylingoError](FfiConverterWaylingoError{}, func(_uniffiStatus *C.RustCallStatus) RustBufferI {
		return GoRustBuffer{
			inner: C.uniffi_waylingo_ffi_fn_method_waylingo_reroute_blocking(
				_pointer, FfiConverterStringINSTANCE.Lower(previousGeojson), FfiConverterChoicesINSTANCE.Lower(choices), FfiConverterOptionalStringINSTANCE.Lower(requestId), _uniffiStatus),
		}
	})
	if _uniffiErr != nil {
		var _uniffiDefaultValue TripOutput
		return _uniffiDefaultValue, _uniffiErr
	} else {
		return FfiConverterTripOutputINSTANCE.Lift(_uniffiRV), nil
	}
}
func (object *Waylingo) Destroy() {
	runtime.SetFinalizer(object, nil)
	object.ffiObject.destroy()
}

type FfiConverterWaylingo struct{}

var FfiConverterWaylingoINSTANCE = FfiConverterWaylingo{}

func (c FfiConverterWaylingo) Lift(handle C.uint64_t) *Waylingo {
	result := &Waylingo{
		newFfiObject(
			handle,
			func(handle C.uint64_t, status *C.RustCallStatus) C.uint64_t {
				return C.uniffi_waylingo_ffi_fn_clone_waylingo(handle, status)
			},
			func(handle C.uint64_t, status *C.RustCallStatus) {
				C.uniffi_waylingo_ffi_fn_free_waylingo(handle, status)
			},
		),
	}
	runtime.SetFinalizer(result, (*Waylingo).Destroy)
	return result
}

func (c FfiConverterWaylingo) Read(reader io.Reader) *Waylingo {
	return c.Lift(C.uint64_t(readUint64(reader)))
}

func (c FfiConverterWaylingo) Lower(value *Waylingo) C.uint64_t {
	// TODO: this is bad - all synchronization from ObjectRuntime.go is discarded here,
	// because the handle will be decremented immediately after this function returns,
	// and someone will be left holding onto a non-locked handle.
	handle := value.ffiObject.incrementPointer("*Waylingo")
	defer value.ffiObject.decrementPointer()
	return handle
}

func (c FfiConverterWaylingo) Write(writer io.Writer, value *Waylingo) {
	writeUint64(writer, uint64(c.Lower(value)))
}

func LiftFromExternalWaylingo(handle uint64) *Waylingo {
	return FfiConverterWaylingoINSTANCE.Lift(C.uint64_t(handle))
}

func LowerToExternalWaylingo(value *Waylingo) uint64 {
	return uint64(FfiConverterWaylingoINSTANCE.Lower(value))
}

type FfiDestroyerWaylingo struct{}

func (_ FfiDestroyerWaylingo) Destroy(value *Waylingo) {
	value.Destroy()
}

// One match for a place the end user named.
type Candidate struct {
	// Pass this in a `LocationChoice` to use this match.
	Id       string
	Label    string
	Position LatLng
	Score    *float64
}

func (r *Candidate) Destroy() {
	FfiDestroyerString{}.Destroy(r.Id)
	FfiDestroyerString{}.Destroy(r.Label)
	FfiDestroyerLatLng{}.Destroy(r.Position)
	FfiDestroyerOptionalFloat64{}.Destroy(r.Score)
}

type FfiConverterCandidate struct{}

var FfiConverterCandidateINSTANCE = FfiConverterCandidate{}

func (c FfiConverterCandidate) Lift(rb RustBufferI) Candidate {
	return LiftFromRustBuffer[Candidate](c, rb)
}

func (c FfiConverterCandidate) Read(reader io.Reader) Candidate {
	return Candidate{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterLatLngINSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
	}
}

func (c FfiConverterCandidate) Lower(value Candidate) C.RustBuffer {
	return LowerIntoRustBuffer[Candidate](c, value)
}

func (c FfiConverterCandidate) LowerExternal(value Candidate) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[Candidate](c, value))
}

func (c FfiConverterCandidate) Write(writer io.Writer, value Candidate) {
	FfiConverterStringINSTANCE.Write(writer, value.Id)
	FfiConverterStringINSTANCE.Write(writer, value.Label)
	FfiConverterLatLngINSTANCE.Write(writer, value.Position)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.Score)
}

type FfiDestroyerCandidate struct{}

func (_ FfiDestroyerCandidate) Destroy(value Candidate) {
	value.Destroy()
}

// Anything not mentioned keeps its value from the previous result.
type Choices struct {
	Locations []LocationChoice
	Stops     []StopChoice
}

func (r *Choices) Destroy() {
	FfiDestroyerSequenceLocationChoice{}.Destroy(r.Locations)
	FfiDestroyerSequenceStopChoice{}.Destroy(r.Stops)
}

type FfiConverterChoices struct{}

var FfiConverterChoicesINSTANCE = FfiConverterChoices{}

func (c FfiConverterChoices) Lift(rb RustBufferI) Choices {
	return LiftFromRustBuffer[Choices](c, rb)
}

func (c FfiConverterChoices) Read(reader io.Reader) Choices {
	return Choices{
		FfiConverterSequenceLocationChoiceINSTANCE.Read(reader),
		FfiConverterSequenceStopChoiceINSTANCE.Read(reader),
	}
}

func (c FfiConverterChoices) Lower(value Choices) C.RustBuffer {
	return LowerIntoRustBuffer[Choices](c, value)
}

func (c FfiConverterChoices) LowerExternal(value Choices) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[Choices](c, value))
}

func (c FfiConverterChoices) Write(writer io.Writer, value Choices) {
	FfiConverterSequenceLocationChoiceINSTANCE.Write(writer, value.Locations)
	FfiConverterSequenceStopChoiceINSTANCE.Write(writer, value.Stops)
}

type FfiDestroyerChoices struct{}

func (_ FfiDestroyerChoices) Destroy(value Choices) {
	value.Destroy()
}

// An electric vehicle: chargers are searched with these limits unless the request
// says otherwise.
type EvSpec struct {
	MinPowerKw *float64
	Connectors []ConnectorKind
}

func (r *EvSpec) Destroy() {
	FfiDestroyerOptionalFloat64{}.Destroy(r.MinPowerKw)
	FfiDestroyerSequenceConnectorKind{}.Destroy(r.Connectors)
}

type FfiConverterEvSpec struct{}

var FfiConverterEvSpecINSTANCE = FfiConverterEvSpec{}

func (c FfiConverterEvSpec) Lift(rb RustBufferI) EvSpec {
	return LiftFromRustBuffer[EvSpec](c, rb)
}

func (c FfiConverterEvSpec) Read(reader io.Reader) EvSpec {
	return EvSpec{
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterSequenceConnectorKindINSTANCE.Read(reader),
	}
}

func (c FfiConverterEvSpec) Lower(value EvSpec) C.RustBuffer {
	return LowerIntoRustBuffer[EvSpec](c, value)
}

func (c FfiConverterEvSpec) LowerExternal(value EvSpec) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[EvSpec](c, value))
}

func (c FfiConverterEvSpec) Write(writer io.Writer, value EvSpec) {
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.MinPowerKw)
	FfiConverterSequenceConnectorKindINSTANCE.Write(writer, value.Connectors)
}

type FfiDestroyerEvSpec struct{}

func (_ FfiDestroyerEvSpec) Destroy(value EvSpec) {
	value.Destroy()
}

type LatLng struct {
	Lat float64
	Lng float64
}

func (r *LatLng) Destroy() {
	FfiDestroyerFloat64{}.Destroy(r.Lat)
	FfiDestroyerFloat64{}.Destroy(r.Lng)
}

type FfiConverterLatLng struct{}

var FfiConverterLatLngINSTANCE = FfiConverterLatLng{}

func (c FfiConverterLatLng) Lift(rb RustBufferI) LatLng {
	return LiftFromRustBuffer[LatLng](c, rb)
}

func (c FfiConverterLatLng) Read(reader io.Reader) LatLng {
	return LatLng{
		FfiConverterFloat64INSTANCE.Read(reader),
		FfiConverterFloat64INSTANCE.Read(reader),
	}
}

func (c FfiConverterLatLng) Lower(value LatLng) C.RustBuffer {
	return LowerIntoRustBuffer[LatLng](c, value)
}

func (c FfiConverterLatLng) LowerExternal(value LatLng) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[LatLng](c, value))
}

func (c FfiConverterLatLng) Write(writer io.Writer, value LatLng) {
	FfiConverterFloat64INSTANCE.Write(writer, value.Lat)
	FfiConverterFloat64INSTANCE.Write(writer, value.Lng)
}

type FfiDestroyerLatLng struct{}

func (_ FfiDestroyerLatLng) Destroy(value LatLng) {
	value.Destroy()
}

// The origin, a waypoint, or the destination.
type Location struct {
	Role LocationRole
	// For a waypoint: its position in the plan, from 0.
	Index *uint32
	// The place as the end user said it.
	Text     string
	ChosenId *string
	Position *LatLng
	// More than one means the text was ambiguous: offer "did you mean ...?".
	Candidates []Candidate
}

func (r *Location) Destroy() {
	FfiDestroyerLocationRole{}.Destroy(r.Role)
	FfiDestroyerOptionalUint32{}.Destroy(r.Index)
	FfiDestroyerString{}.Destroy(r.Text)
	FfiDestroyerOptionalString{}.Destroy(r.ChosenId)
	FfiDestroyerOptionalLatLng{}.Destroy(r.Position)
	FfiDestroyerSequenceCandidate{}.Destroy(r.Candidates)
}

type FfiConverterLocation struct{}

var FfiConverterLocationINSTANCE = FfiConverterLocation{}

func (c FfiConverterLocation) Lift(rb RustBufferI) Location {
	return LiftFromRustBuffer[Location](c, rb)
}

func (c FfiConverterLocation) Read(reader io.Reader) Location {
	return Location{
		FfiConverterLocationRoleINSTANCE.Read(reader),
		FfiConverterOptionalUint32INSTANCE.Read(reader),
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalLatLngINSTANCE.Read(reader),
		FfiConverterSequenceCandidateINSTANCE.Read(reader),
	}
}

func (c FfiConverterLocation) Lower(value Location) C.RustBuffer {
	return LowerIntoRustBuffer[Location](c, value)
}

func (c FfiConverterLocation) LowerExternal(value Location) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[Location](c, value))
}

func (c FfiConverterLocation) Write(writer io.Writer, value Location) {
	FfiConverterLocationRoleINSTANCE.Write(writer, value.Role)
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.Index)
	FfiConverterStringINSTANCE.Write(writer, value.Text)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.ChosenId)
	FfiConverterOptionalLatLngINSTANCE.Write(writer, value.Position)
	FfiConverterSequenceCandidateINSTANCE.Write(writer, value.Candidates)
}

type FfiDestroyerLocation struct{}

func (_ FfiDestroyerLocation) Destroy(value Location) {
	value.Destroy()
}

// Use another candidate for an ambiguous place ("did you mean ...?"): the id is
// one of the location feature's `candidates[].id`.
type LocationChoice struct {
	Role LocationRole
	// For a waypoint: its position in the plan's waypoints, from 0.
	Index       *uint32
	CandidateId string
}

func (r *LocationChoice) Destroy() {
	FfiDestroyerLocationRole{}.Destroy(r.Role)
	FfiDestroyerOptionalUint32{}.Destroy(r.Index)
	FfiDestroyerString{}.Destroy(r.CandidateId)
}

type FfiConverterLocationChoice struct{}

var FfiConverterLocationChoiceINSTANCE = FfiConverterLocationChoice{}

func (c FfiConverterLocationChoice) Lift(rb RustBufferI) LocationChoice {
	return LiftFromRustBuffer[LocationChoice](c, rb)
}

func (c FfiConverterLocationChoice) Read(reader io.Reader) LocationChoice {
	return LocationChoice{
		FfiConverterLocationRoleINSTANCE.Read(reader),
		FfiConverterOptionalUint32INSTANCE.Read(reader),
		FfiConverterStringINSTANCE.Read(reader),
	}
}

func (c FfiConverterLocationChoice) Lower(value LocationChoice) C.RustBuffer {
	return LowerIntoRustBuffer[LocationChoice](c, value)
}

func (c FfiConverterLocationChoice) LowerExternal(value LocationChoice) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[LocationChoice](c, value))
}

func (c FfiConverterLocationChoice) Write(writer io.Writer, value LocationChoice) {
	FfiConverterLocationRoleINSTANCE.Write(writer, value.Role)
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.Index)
	FfiConverterStringINSTANCE.Write(writer, value.CandidateId)
}

type FfiDestroyerLocationChoice struct{}

func (_ FfiDestroyerLocationChoice) Destroy(value LocationChoice) {
	value.Destroy()
}

// What `parse` returns: the plan only. Nothing has been looked up on the map, so
// places are the names from the request, not coordinates.
type ParseOutput struct {
	// The whole parse result document, JSON.
	Json   string
	Status ParseStatus
	// Why there is no plan, when `status` is `FAILED`. The same codes as `plan`.
	ErrorCode    *ErrorCode
	ErrorMessage *string
	// The plan, JSON: the same `plan` a `plan` call puts in its GeoJSON.
	PlanJson *string
	PlanHash *string
	LlmCalls uint32
}

func (r *ParseOutput) Destroy() {
	FfiDestroyerString{}.Destroy(r.Json)
	FfiDestroyerParseStatus{}.Destroy(r.Status)
	FfiDestroyerOptionalErrorCode{}.Destroy(r.ErrorCode)
	FfiDestroyerOptionalString{}.Destroy(r.ErrorMessage)
	FfiDestroyerOptionalString{}.Destroy(r.PlanJson)
	FfiDestroyerOptionalString{}.Destroy(r.PlanHash)
	FfiDestroyerUint32{}.Destroy(r.LlmCalls)
}

type FfiConverterParseOutput struct{}

var FfiConverterParseOutputINSTANCE = FfiConverterParseOutput{}

func (c FfiConverterParseOutput) Lift(rb RustBufferI) ParseOutput {
	return LiftFromRustBuffer[ParseOutput](c, rb)
}

func (c FfiConverterParseOutput) Read(reader io.Reader) ParseOutput {
	return ParseOutput{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterParseStatusINSTANCE.Read(reader),
		FfiConverterOptionalErrorCodeINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterUint32INSTANCE.Read(reader),
	}
}

func (c FfiConverterParseOutput) Lower(value ParseOutput) C.RustBuffer {
	return LowerIntoRustBuffer[ParseOutput](c, value)
}

func (c FfiConverterParseOutput) LowerExternal(value ParseOutput) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[ParseOutput](c, value))
}

func (c FfiConverterParseOutput) Write(writer io.Writer, value ParseOutput) {
	FfiConverterStringINSTANCE.Write(writer, value.Json)
	FfiConverterParseStatusINSTANCE.Write(writer, value.Status)
	FfiConverterOptionalErrorCodeINSTANCE.Write(writer, value.ErrorCode)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.ErrorMessage)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.PlanJson)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.PlanHash)
	FfiConverterUint32INSTANCE.Write(writer, value.LlmCalls)
}

type FfiDestroyerParseOutput struct{}

func (_ FfiDestroyerParseOutput) Destroy(value ParseOutput) {
	value.Destroy()
}

// A place found along the route. Map provider content: show it, never send it to
// an LLM.
type Place struct {
	// Pass this in a `StopChoice` to choose the place.
	ProviderPlaceId string
	Name            string
	Brand           *string
	Address         *string
	Position        LatLng
	// Added travel time, seconds, when known.
	DetourS *float64
	// Added distance, metres, when known.
	DetourM *float64
	// Straight-line distance from the anchor point, metres.
	DistanceFromAnchorM float64
}

func (r *Place) Destroy() {
	FfiDestroyerString{}.Destroy(r.ProviderPlaceId)
	FfiDestroyerString{}.Destroy(r.Name)
	FfiDestroyerOptionalString{}.Destroy(r.Brand)
	FfiDestroyerOptionalString{}.Destroy(r.Address)
	FfiDestroyerLatLng{}.Destroy(r.Position)
	FfiDestroyerOptionalFloat64{}.Destroy(r.DetourS)
	FfiDestroyerOptionalFloat64{}.Destroy(r.DetourM)
	FfiDestroyerFloat64{}.Destroy(r.DistanceFromAnchorM)
}

type FfiConverterPlace struct{}

var FfiConverterPlaceINSTANCE = FfiConverterPlace{}

func (c FfiConverterPlace) Lift(rb RustBufferI) Place {
	return LiftFromRustBuffer[Place](c, rb)
}

func (c FfiConverterPlace) Read(reader io.Reader) Place {
	return Place{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterLatLngINSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterFloat64INSTANCE.Read(reader),
	}
}

func (c FfiConverterPlace) Lower(value Place) C.RustBuffer {
	return LowerIntoRustBuffer[Place](c, value)
}

func (c FfiConverterPlace) LowerExternal(value Place) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[Place](c, value))
}

func (c FfiConverterPlace) Write(writer io.Writer, value Place) {
	FfiConverterStringINSTANCE.Write(writer, value.ProviderPlaceId)
	FfiConverterStringINSTANCE.Write(writer, value.Name)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.Brand)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.Address)
	FfiConverterLatLngINSTANCE.Write(writer, value.Position)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.DetourS)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.DetourM)
	FfiConverterFloat64INSTANCE.Write(writer, value.DistanceFromAnchorM)
}

type FfiDestroyerPlace struct{}

func (_ FfiDestroyerPlace) Destroy(value Place) {
	value.Destroy()
}

// A place the end user has named, such as "home". Only the name is shown to the
// LLM; the position is used for routing.
type SavedPlace struct {
	Name     string
	Location LatLng
}

func (r *SavedPlace) Destroy() {
	FfiDestroyerString{}.Destroy(r.Name)
	FfiDestroyerLatLng{}.Destroy(r.Location)
}

type FfiConverterSavedPlace struct{}

var FfiConverterSavedPlaceINSTANCE = FfiConverterSavedPlace{}

func (c FfiConverterSavedPlace) Lift(rb RustBufferI) SavedPlace {
	return LiftFromRustBuffer[SavedPlace](c, rb)
}

func (c FfiConverterSavedPlace) Read(reader io.Reader) SavedPlace {
	return SavedPlace{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterLatLngINSTANCE.Read(reader),
	}
}

func (c FfiConverterSavedPlace) Lower(value SavedPlace) C.RustBuffer {
	return LowerIntoRustBuffer[SavedPlace](c, value)
}

func (c FfiConverterSavedPlace) LowerExternal(value SavedPlace) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[SavedPlace](c, value))
}

func (c FfiConverterSavedPlace) Write(writer io.Writer, value SavedPlace) {
	FfiConverterStringINSTANCE.Write(writer, value.Name)
	FfiConverterLatLngINSTANCE.Write(writer, value.Location)
}

type FfiDestroyerSavedPlace struct{}

func (_ FfiDestroyerSavedPlace) Destroy(value SavedPlace) {
	value.Destroy()
}

// Developer settings for searching. Unset fields keep Waylingo's defaults; a value
// the end user says in the request ("within 5 minutes") wins for that request.
type SearchSettings struct {
	// Prefer places within this distance of each anchor point, metres. Default 5 000.
	AnchorRadiusM *uint32
	// Route searched on each side of an anchor, metres. Default 3 x radius.
	SearchSpanM *uint32
	// Results asked per search (capped by the provider). Default 20.
	SearchLimit *uint8
	// Largest detour accepted, seconds. Default 600.
	MaxDetourS *uint32
	// Options returned per stop (the pick plus alternatives), 1 to 5. Default 3.
	TopN *uint8
	// Never use a place beyond the radius. Default false.
	StrictRadius *bool
}

func (r *SearchSettings) Destroy() {
	FfiDestroyerOptionalUint32{}.Destroy(r.AnchorRadiusM)
	FfiDestroyerOptionalUint32{}.Destroy(r.SearchSpanM)
	FfiDestroyerOptionalUint8{}.Destroy(r.SearchLimit)
	FfiDestroyerOptionalUint32{}.Destroy(r.MaxDetourS)
	FfiDestroyerOptionalUint8{}.Destroy(r.TopN)
	FfiDestroyerOptionalBool{}.Destroy(r.StrictRadius)
}

type FfiConverterSearchSettings struct{}

var FfiConverterSearchSettingsINSTANCE = FfiConverterSearchSettings{}

func (c FfiConverterSearchSettings) Lift(rb RustBufferI) SearchSettings {
	return LiftFromRustBuffer[SearchSettings](c, rb)
}

func (c FfiConverterSearchSettings) Read(reader io.Reader) SearchSettings {
	return SearchSettings{
		FfiConverterOptionalUint32INSTANCE.Read(reader),
		FfiConverterOptionalUint32INSTANCE.Read(reader),
		FfiConverterOptionalUint8INSTANCE.Read(reader),
		FfiConverterOptionalUint32INSTANCE.Read(reader),
		FfiConverterOptionalUint8INSTANCE.Read(reader),
		FfiConverterOptionalBoolINSTANCE.Read(reader),
	}
}

func (c FfiConverterSearchSettings) Lower(value SearchSettings) C.RustBuffer {
	return LowerIntoRustBuffer[SearchSettings](c, value)
}

func (c FfiConverterSearchSettings) LowerExternal(value SearchSettings) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[SearchSettings](c, value))
}

func (c FfiConverterSearchSettings) Write(writer io.Writer, value SearchSettings) {
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.AnchorRadiusM)
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.SearchSpanM)
	FfiConverterOptionalUint8INSTANCE.Write(writer, value.SearchLimit)
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.MaxDetourS)
	FfiConverterOptionalUint8INSTANCE.Write(writer, value.TopN)
	FfiConverterOptionalBoolINSTANCE.Write(writer, value.StrictRadius)
}

type FfiDestroyerSearchSettings struct{}

func (_ FfiDestroyerSearchSettings) Destroy(value SearchSettings) {
	value.Destroy()
}

// A stop that was found.
type Stop struct {
	StopRequestId string
	// 0 for single stops; 0, 1, 2… for "every N" stops.
	Occurrence   uint32
	Pick         Place
	Alternatives []Place
	// Estimated arrival, seconds from departure.
	EtaS *float64
	// Nothing was within the radius; the pick is the nearest place beyond it.
	BeyondRadius bool
	UserChoice   *UserChoice
}

func (r *Stop) Destroy() {
	FfiDestroyerString{}.Destroy(r.StopRequestId)
	FfiDestroyerUint32{}.Destroy(r.Occurrence)
	FfiDestroyerPlace{}.Destroy(r.Pick)
	FfiDestroyerSequencePlace{}.Destroy(r.Alternatives)
	FfiDestroyerOptionalFloat64{}.Destroy(r.EtaS)
	FfiDestroyerBool{}.Destroy(r.BeyondRadius)
	FfiDestroyerOptionalUserChoice{}.Destroy(r.UserChoice)
}

type FfiConverterStop struct{}

var FfiConverterStopINSTANCE = FfiConverterStop{}

func (c FfiConverterStop) Lift(rb RustBufferI) Stop {
	return LiftFromRustBuffer[Stop](c, rb)
}

func (c FfiConverterStop) Read(reader io.Reader) Stop {
	return Stop{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterUint32INSTANCE.Read(reader),
		FfiConverterPlaceINSTANCE.Read(reader),
		FfiConverterSequencePlaceINSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterBoolINSTANCE.Read(reader),
		FfiConverterOptionalUserChoiceINSTANCE.Read(reader),
	}
}

func (c FfiConverterStop) Lower(value Stop) C.RustBuffer {
	return LowerIntoRustBuffer[Stop](c, value)
}

func (c FfiConverterStop) LowerExternal(value Stop) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[Stop](c, value))
}

func (c FfiConverterStop) Write(writer io.Writer, value Stop) {
	FfiConverterStringINSTANCE.Write(writer, value.StopRequestId)
	FfiConverterUint32INSTANCE.Write(writer, value.Occurrence)
	FfiConverterPlaceINSTANCE.Write(writer, value.Pick)
	FfiConverterSequencePlaceINSTANCE.Write(writer, value.Alternatives)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.EtaS)
	FfiConverterBoolINSTANCE.Write(writer, value.BeyondRadius)
	FfiConverterOptionalUserChoiceINSTANCE.Write(writer, value.UserChoice)
}

type FfiDestroyerStop struct{}

func (_ FfiDestroyerStop) Destroy(value Stop) {
	value.Destroy()
}

// A choice for one stop, identified as in the result's stop features.
type StopChoice struct {
	StopRequestId string
	Occurrence    uint32
	Pick          StopPick
}

func (r *StopChoice) Destroy() {
	FfiDestroyerString{}.Destroy(r.StopRequestId)
	FfiDestroyerUint32{}.Destroy(r.Occurrence)
	FfiDestroyerStopPick{}.Destroy(r.Pick)
}

type FfiConverterStopChoice struct{}

var FfiConverterStopChoiceINSTANCE = FfiConverterStopChoice{}

func (c FfiConverterStopChoice) Lift(rb RustBufferI) StopChoice {
	return LiftFromRustBuffer[StopChoice](c, rb)
}

func (c FfiConverterStopChoice) Read(reader io.Reader) StopChoice {
	return StopChoice{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterUint32INSTANCE.Read(reader),
		FfiConverterStopPickINSTANCE.Read(reader),
	}
}

func (c FfiConverterStopChoice) Lower(value StopChoice) C.RustBuffer {
	return LowerIntoRustBuffer[StopChoice](c, value)
}

func (c FfiConverterStopChoice) LowerExternal(value StopChoice) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[StopChoice](c, value))
}

func (c FfiConverterStopChoice) Write(writer io.Writer, value StopChoice) {
	FfiConverterStringINSTANCE.Write(writer, value.StopRequestId)
	FfiConverterUint32INSTANCE.Write(writer, value.Occurrence)
	FfiConverterStopPickINSTANCE.Write(writer, value.Pick)
}

type FfiDestroyerStopChoice struct{}

func (_ FfiDestroyerStopChoice) Destroy(value StopChoice) {
	value.Destroy()
}

// What the end user said, and what the app knows about the trip.
type TripInput struct {
	// The request as the end user typed or said it.
	Query string
	// Where the end user is now. Needed unless the request names a start.
	CurrentLocation *LatLng
	HeadingDeg      *float64
	// For example "en-GB". Helps the LLM read units and place names.
	Locale      *string
	SavedPlaces []SavedPlace
	// The destination of a route already being driven, when the request does not
	// name one ("coffee in 20 minutes").
	ActiveDestination *LatLng
	Ev                *EvSpec
	Avoid             []AvoidKind
	// RFC 3339; unset means now.
	DepartureTime *string
	// IANA name, for example "Europe/Amsterdam".
	Timezone *string
	// Echoed in the result, for your logs.
	RequestId *string
}

func (r *TripInput) Destroy() {
	FfiDestroyerString{}.Destroy(r.Query)
	FfiDestroyerOptionalLatLng{}.Destroy(r.CurrentLocation)
	FfiDestroyerOptionalFloat64{}.Destroy(r.HeadingDeg)
	FfiDestroyerOptionalString{}.Destroy(r.Locale)
	FfiDestroyerSequenceSavedPlace{}.Destroy(r.SavedPlaces)
	FfiDestroyerOptionalLatLng{}.Destroy(r.ActiveDestination)
	FfiDestroyerOptionalEvSpec{}.Destroy(r.Ev)
	FfiDestroyerSequenceAvoidKind{}.Destroy(r.Avoid)
	FfiDestroyerOptionalString{}.Destroy(r.DepartureTime)
	FfiDestroyerOptionalString{}.Destroy(r.Timezone)
	FfiDestroyerOptionalString{}.Destroy(r.RequestId)
}

type FfiConverterTripInput struct{}

var FfiConverterTripInputINSTANCE = FfiConverterTripInput{}

func (c FfiConverterTripInput) Lift(rb RustBufferI) TripInput {
	return LiftFromRustBuffer[TripInput](c, rb)
}

func (c FfiConverterTripInput) Read(reader io.Reader) TripInput {
	return TripInput{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterOptionalLatLngINSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterSequenceSavedPlaceINSTANCE.Read(reader),
		FfiConverterOptionalLatLngINSTANCE.Read(reader),
		FfiConverterOptionalEvSpecINSTANCE.Read(reader),
		FfiConverterSequenceAvoidKindINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
	}
}

func (c FfiConverterTripInput) Lower(value TripInput) C.RustBuffer {
	return LowerIntoRustBuffer[TripInput](c, value)
}

func (c FfiConverterTripInput) LowerExternal(value TripInput) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[TripInput](c, value))
}

func (c FfiConverterTripInput) Write(writer io.Writer, value TripInput) {
	FfiConverterStringINSTANCE.Write(writer, value.Query)
	FfiConverterOptionalLatLngINSTANCE.Write(writer, value.CurrentLocation)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.HeadingDeg)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.Locale)
	FfiConverterSequenceSavedPlaceINSTANCE.Write(writer, value.SavedPlaces)
	FfiConverterOptionalLatLngINSTANCE.Write(writer, value.ActiveDestination)
	FfiConverterOptionalEvSpecINSTANCE.Write(writer, value.Ev)
	FfiConverterSequenceAvoidKindINSTANCE.Write(writer, value.Avoid)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.DepartureTime)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.Timezone)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.RequestId)
}

type FfiDestroyerTripInput struct{}

func (_ FfiDestroyerTripInput) Destroy(value TripInput) {
	value.Destroy()
}

// The result of `plan` or `reroute`.
type TripOutput struct {
	// The full GeoJSON document. Draw it, and pass it to `reroute` after the end
	// user chooses.
	Geojson string
	Status  TripStatus
	// Why there is no usable trip, when `status` is `FAILED`. See `is_retryable`
	// and `needs_user` for how to react.
	ErrorCode    *ErrorCode
	ErrorMessage *string
	Stops        []Stop
	Unresolved   []UnresolvedStop
	Locations    []Location
	// Route length and time, when there is a route.
	RouteM      *float64
	RouteS      *float64
	Warnings    []string
	Assumptions []string
	// Must be shown with the map, as the map provider's terms require.
	Attribution string
	LlmCalls    uint32
	MapCalls    uint32
}

func (r *TripOutput) Destroy() {
	FfiDestroyerString{}.Destroy(r.Geojson)
	FfiDestroyerTripStatus{}.Destroy(r.Status)
	FfiDestroyerOptionalErrorCode{}.Destroy(r.ErrorCode)
	FfiDestroyerOptionalString{}.Destroy(r.ErrorMessage)
	FfiDestroyerSequenceStop{}.Destroy(r.Stops)
	FfiDestroyerSequenceUnresolvedStop{}.Destroy(r.Unresolved)
	FfiDestroyerSequenceLocation{}.Destroy(r.Locations)
	FfiDestroyerOptionalFloat64{}.Destroy(r.RouteM)
	FfiDestroyerOptionalFloat64{}.Destroy(r.RouteS)
	FfiDestroyerSequenceString{}.Destroy(r.Warnings)
	FfiDestroyerSequenceString{}.Destroy(r.Assumptions)
	FfiDestroyerString{}.Destroy(r.Attribution)
	FfiDestroyerUint32{}.Destroy(r.LlmCalls)
	FfiDestroyerUint32{}.Destroy(r.MapCalls)
}

type FfiConverterTripOutput struct{}

var FfiConverterTripOutputINSTANCE = FfiConverterTripOutput{}

func (c FfiConverterTripOutput) Lift(rb RustBufferI) TripOutput {
	return LiftFromRustBuffer[TripOutput](c, rb)
}

func (c FfiConverterTripOutput) Read(reader io.Reader) TripOutput {
	return TripOutput{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterTripStatusINSTANCE.Read(reader),
		FfiConverterOptionalErrorCodeINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterSequenceStopINSTANCE.Read(reader),
		FfiConverterSequenceUnresolvedStopINSTANCE.Read(reader),
		FfiConverterSequenceLocationINSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterSequenceStringINSTANCE.Read(reader),
		FfiConverterSequenceStringINSTANCE.Read(reader),
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterUint32INSTANCE.Read(reader),
		FfiConverterUint32INSTANCE.Read(reader),
	}
}

func (c FfiConverterTripOutput) Lower(value TripOutput) C.RustBuffer {
	return LowerIntoRustBuffer[TripOutput](c, value)
}

func (c FfiConverterTripOutput) LowerExternal(value TripOutput) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[TripOutput](c, value))
}

func (c FfiConverterTripOutput) Write(writer io.Writer, value TripOutput) {
	FfiConverterStringINSTANCE.Write(writer, value.Geojson)
	FfiConverterTripStatusINSTANCE.Write(writer, value.Status)
	FfiConverterOptionalErrorCodeINSTANCE.Write(writer, value.ErrorCode)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.ErrorMessage)
	FfiConverterSequenceStopINSTANCE.Write(writer, value.Stops)
	FfiConverterSequenceUnresolvedStopINSTANCE.Write(writer, value.Unresolved)
	FfiConverterSequenceLocationINSTANCE.Write(writer, value.Locations)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.RouteM)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.RouteS)
	FfiConverterSequenceStringINSTANCE.Write(writer, value.Warnings)
	FfiConverterSequenceStringINSTANCE.Write(writer, value.Assumptions)
	FfiConverterStringINSTANCE.Write(writer, value.Attribution)
	FfiConverterUint32INSTANCE.Write(writer, value.LlmCalls)
	FfiConverterUint32INSTANCE.Write(writer, value.MapCalls)
}

type FfiDestroyerTripOutput struct{}

func (_ FfiDestroyerTripOutput) Destroy(value TripOutput) {
	value.Destroy()
}

// A stop without a place.
type UnresolvedStop struct {
	StopRequestId string
	Occurrence    uint32
	Reason        UnresolvedReason
	// For `ProviderError`: what went wrong (for example `ProviderRateLimited`, to
	// retry later). See `is_retryable`.
	ErrorCode *ErrorCode
	Detail    *string
	// For a skipped stop: the places it offered, to bring it back.
	Options []Place
}

func (r *UnresolvedStop) Destroy() {
	FfiDestroyerString{}.Destroy(r.StopRequestId)
	FfiDestroyerUint32{}.Destroy(r.Occurrence)
	FfiDestroyerUnresolvedReason{}.Destroy(r.Reason)
	FfiDestroyerOptionalErrorCode{}.Destroy(r.ErrorCode)
	FfiDestroyerOptionalString{}.Destroy(r.Detail)
	FfiDestroyerSequencePlace{}.Destroy(r.Options)
}

type FfiConverterUnresolvedStop struct{}

var FfiConverterUnresolvedStopINSTANCE = FfiConverterUnresolvedStop{}

func (c FfiConverterUnresolvedStop) Lift(rb RustBufferI) UnresolvedStop {
	return LiftFromRustBuffer[UnresolvedStop](c, rb)
}

func (c FfiConverterUnresolvedStop) Read(reader io.Reader) UnresolvedStop {
	return UnresolvedStop{
		FfiConverterStringINSTANCE.Read(reader),
		FfiConverterUint32INSTANCE.Read(reader),
		FfiConverterUnresolvedReasonINSTANCE.Read(reader),
		FfiConverterOptionalErrorCodeINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterSequencePlaceINSTANCE.Read(reader),
	}
}

func (c FfiConverterUnresolvedStop) Lower(value UnresolvedStop) C.RustBuffer {
	return LowerIntoRustBuffer[UnresolvedStop](c, value)
}

func (c FfiConverterUnresolvedStop) LowerExternal(value UnresolvedStop) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[UnresolvedStop](c, value))
}

func (c FfiConverterUnresolvedStop) Write(writer io.Writer, value UnresolvedStop) {
	FfiConverterStringINSTANCE.Write(writer, value.StopRequestId)
	FfiConverterUint32INSTANCE.Write(writer, value.Occurrence)
	FfiConverterUnresolvedReasonINSTANCE.Write(writer, value.Reason)
	FfiConverterOptionalErrorCodeINSTANCE.Write(writer, value.ErrorCode)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.Detail)
	FfiConverterSequencePlaceINSTANCE.Write(writer, value.Options)
}

type FfiDestroyerUnresolvedStop struct{}

func (_ FfiDestroyerUnresolvedStop) Destroy(value UnresolvedStop) {
	value.Destroy()
}

type WaylingoConfig struct {
	MapProvider MapProvider
	Llm         LlmBackend
	// Send map requests to your own proxy instead of the provider's host. The map
	// key may then be empty, or carry your proxy's own token.
	MapBaseUrl *string
	Settings   *SearchSettings
	// Most map requests per query, retries included. Default 25.
	MaxMapCalls *uint32
	// Map requests per second across every query on this instance. Default 4.5
	// (under TomTom's default 5 per second); raise it to match your plan.
	MapRequestsPerSecond *float64
	// Longest a whole query may take, milliseconds, including waiting for map
	// request slots. Default 60 000; at least 1 000.
	TimeoutMs *uint32
}

func (r *WaylingoConfig) Destroy() {
	FfiDestroyerMapProvider{}.Destroy(r.MapProvider)
	FfiDestroyerLlmBackend{}.Destroy(r.Llm)
	FfiDestroyerOptionalString{}.Destroy(r.MapBaseUrl)
	FfiDestroyerOptionalSearchSettings{}.Destroy(r.Settings)
	FfiDestroyerOptionalUint32{}.Destroy(r.MaxMapCalls)
	FfiDestroyerOptionalFloat64{}.Destroy(r.MapRequestsPerSecond)
	FfiDestroyerOptionalUint32{}.Destroy(r.TimeoutMs)
}

type FfiConverterWaylingoConfig struct{}

var FfiConverterWaylingoConfigINSTANCE = FfiConverterWaylingoConfig{}

func (c FfiConverterWaylingoConfig) Lift(rb RustBufferI) WaylingoConfig {
	return LiftFromRustBuffer[WaylingoConfig](c, rb)
}

func (c FfiConverterWaylingoConfig) Read(reader io.Reader) WaylingoConfig {
	return WaylingoConfig{
		FfiConverterMapProviderINSTANCE.Read(reader),
		FfiConverterLlmBackendINSTANCE.Read(reader),
		FfiConverterOptionalStringINSTANCE.Read(reader),
		FfiConverterOptionalSearchSettingsINSTANCE.Read(reader),
		FfiConverterOptionalUint32INSTANCE.Read(reader),
		FfiConverterOptionalFloat64INSTANCE.Read(reader),
		FfiConverterOptionalUint32INSTANCE.Read(reader),
	}
}

func (c FfiConverterWaylingoConfig) Lower(value WaylingoConfig) C.RustBuffer {
	return LowerIntoRustBuffer[WaylingoConfig](c, value)
}

func (c FfiConverterWaylingoConfig) LowerExternal(value WaylingoConfig) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[WaylingoConfig](c, value))
}

func (c FfiConverterWaylingoConfig) Write(writer io.Writer, value WaylingoConfig) {
	FfiConverterMapProviderINSTANCE.Write(writer, value.MapProvider)
	FfiConverterLlmBackendINSTANCE.Write(writer, value.Llm)
	FfiConverterOptionalStringINSTANCE.Write(writer, value.MapBaseUrl)
	FfiConverterOptionalSearchSettingsINSTANCE.Write(writer, value.Settings)
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.MaxMapCalls)
	FfiConverterOptionalFloat64INSTANCE.Write(writer, value.MapRequestsPerSecond)
	FfiConverterOptionalUint32INSTANCE.Write(writer, value.TimeoutMs)
}

type FfiDestroyerWaylingoConfig struct{}

func (_ FfiDestroyerWaylingoConfig) Destroy(value WaylingoConfig) {
	value.Destroy()
}

type AvoidKind uint

const (
	AvoidKindTolls    AvoidKind = 1
	AvoidKindHighways AvoidKind = 2
	AvoidKindFerries  AvoidKind = 3
)

type FfiConverterAvoidKind struct{}

var FfiConverterAvoidKindINSTANCE = FfiConverterAvoidKind{}

func (c FfiConverterAvoidKind) Lift(rb RustBufferI) AvoidKind {
	return LiftFromRustBuffer[AvoidKind](c, rb)
}

func (c FfiConverterAvoidKind) Lower(value AvoidKind) C.RustBuffer {
	return LowerIntoRustBuffer[AvoidKind](c, value)
}

func (c FfiConverterAvoidKind) LowerExternal(value AvoidKind) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[AvoidKind](c, value))
}
func (FfiConverterAvoidKind) Read(reader io.Reader) AvoidKind {
	id := readInt32(reader)
	return AvoidKind(id)
}

func (FfiConverterAvoidKind) Write(writer io.Writer, value AvoidKind) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerAvoidKind struct{}

func (_ FfiDestroyerAvoidKind) Destroy(value AvoidKind) {
}

type ConnectorKind uint

const (
	ConnectorKindCcs1    ConnectorKind = 1
	ConnectorKindCcs2    ConnectorKind = 2
	ConnectorKindChademo ConnectorKind = 3
	ConnectorKindType1   ConnectorKind = 4
	ConnectorKindType2   ConnectorKind = 5
	ConnectorKindNacs    ConnectorKind = 6
)

type FfiConverterConnectorKind struct{}

var FfiConverterConnectorKindINSTANCE = FfiConverterConnectorKind{}

func (c FfiConverterConnectorKind) Lift(rb RustBufferI) ConnectorKind {
	return LiftFromRustBuffer[ConnectorKind](c, rb)
}

func (c FfiConverterConnectorKind) Lower(value ConnectorKind) C.RustBuffer {
	return LowerIntoRustBuffer[ConnectorKind](c, value)
}

func (c FfiConverterConnectorKind) LowerExternal(value ConnectorKind) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[ConnectorKind](c, value))
}
func (FfiConverterConnectorKind) Read(reader io.Reader) ConnectorKind {
	id := readInt32(reader)
	return ConnectorKind(id)
}

func (FfiConverterConnectorKind) Write(writer io.Writer, value ConnectorKind) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerConnectorKind struct{}

func (_ FfiDestroyerConnectorKind) Destroy(value ConnectorKind) {
}

// Why a result has no usable trip. Codes are only ever added; `Unknown` stands in
// for a code from a newer version.
type ErrorCode uint

const (
	// Not a trip request. Ask the end user to rephrase.
	ErrorCodeNotUnderstood ErrorCode = 1
	// No destination was named and no active route was passed. Ask "where to?".
	ErrorCodeNeedsDestination ErrorCode = 2
	// The trip starts at the current location, which the app did not pass. Pass
	// `current_location`, or ask the end user where to start.
	ErrorCodeNeedsCurrentLocation ErrorCode = 3
	// The LLM's plan was still invalid after the repair attempts. Ask the end user
	// to rephrase; if it happens often, try a stronger model.
	ErrorCodeInvalidPlan ErrorCode = 4
	// No place was found for a location in the request. Show the text that was
	// searched and ask for a more precise one.
	ErrorCodeNoGeocode ErrorCode = 5
	// The map provider found no route between the locations (for example, across
	// water with no ferry).
	ErrorCodeNoRoute ErrorCode = 6
	// 401 or 403: the LLM key is wrong, expired, or lacks access to the model.
	ErrorCodeLlmAuth ErrorCode = 7
	// Still rate-limited (429) after the retries. Retry later or raise the limit.
	ErrorCodeLlmRateLimited ErrorCode = 8
	// The LLM account's quota or credit is used up. Add credit or raise the limit.
	ErrorCodeLlmQuotaExceeded ErrorCode = 9
	// Another 4xx, usually a wrong or retired model name or an unsupported
	// parameter. Retrying will not help.
	ErrorCodeLlmBadRequest ErrorCode = 10
	// The endpoint answered in a format Waylingo cannot read: its API changed, or
	// it is not OpenAI-compatible.
	ErrorCodeLlmBadResponse ErrorCode = 11
	// The model declined the request.
	ErrorCodeLlmRefused ErrorCode = 12
	// 5xx or timeouts after the retries. Retry later.
	ErrorCodeLlmUnavailable ErrorCode = 13
	// The LLM endpoint could not be reached (network, DNS or TLS). Check
	// connectivity; on a phone, often no signal.
	ErrorCodeLlmUnreachable ErrorCode = 14
	// 401 or 403: the map key is wrong, expired, or lacks a needed product.
	ErrorCodeProviderAuth ErrorCode = 15
	// The map plan's quota is used up. Only reported when the provider says so
	// clearly; some providers report it as `ProviderAuth` or `ProviderRateLimited`.
	ErrorCodeProviderQuotaExceeded ErrorCode = 16
	// Still rate-limited (429) after the retries. Retry later or lower
	// `map_requests_per_second`.
	ErrorCodeProviderRateLimited ErrorCode = 17
	// The provider rejected a request (another 4xx).
	ErrorCodeProviderBadRequest ErrorCode = 18
	// The provider answered in a format Waylingo cannot read: its API changed.
	ErrorCodeProviderBadResponse ErrorCode = 19
	// 5xx from the provider after the retries. Retry later.
	ErrorCodeProviderUnavailable ErrorCode = 20
	// The provider could not be reached (network, DNS or TLS).
	ErrorCodeProviderUnreachable ErrorCode = 21
	// A bug in Waylingo. Please report it with the `message`.
	ErrorCodeInternal ErrorCode = 22
	// A code this version does not know, from a result made by a newer version.
	ErrorCodeUnknown ErrorCode = 23
)

type FfiConverterErrorCode struct{}

var FfiConverterErrorCodeINSTANCE = FfiConverterErrorCode{}

func (c FfiConverterErrorCode) Lift(rb RustBufferI) ErrorCode {
	return LiftFromRustBuffer[ErrorCode](c, rb)
}

func (c FfiConverterErrorCode) Lower(value ErrorCode) C.RustBuffer {
	return LowerIntoRustBuffer[ErrorCode](c, value)
}

func (c FfiConverterErrorCode) LowerExternal(value ErrorCode) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[ErrorCode](c, value))
}
func (FfiConverterErrorCode) Read(reader io.Reader) ErrorCode {
	id := readInt32(reader)
	return ErrorCode(id)
}

func (FfiConverterErrorCode) Write(writer io.Writer, value ErrorCode) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerErrorCode struct{}

func (_ FfiDestroyerErrorCode) Destroy(value ErrorCode) {
}

// Which LLM reads the request text. It only ever sees the text, the locale and the
// names of saved places; map data never reaches it.
//
// `base_url` sends the LLM calls to your own server or proxy instead of the
// provider (for example, to keep the provider key off end users' devices). It
// must speak the provider's OpenAI-compatible API.
type LlmBackend interface {
	Destroy()
}

// Anthropic's Claude. `model` defaults to [`DEFAULT_ANTHROPIC_MODEL`].
type LlmBackendAnthropic struct {
	Model   *string
	BaseUrl *string
}

func (e LlmBackendAnthropic) Destroy() {
	FfiDestroyerOptionalString{}.Destroy(e.Model)
	FfiDestroyerOptionalString{}.Destroy(e.BaseUrl)
}

type LlmBackendOpenAi struct {
	Model   string
	BaseUrl *string
}

func (e LlmBackendOpenAi) Destroy() {
	FfiDestroyerString{}.Destroy(e.Model)
	FfiDestroyerOptionalString{}.Destroy(e.BaseUrl)
}

// Google Gemini through its OpenAI-compatible endpoint.
type LlmBackendGemini struct {
	Model   string
	BaseUrl *string
}

func (e LlmBackendGemini) Destroy() {
	FfiDestroyerString{}.Destroy(e.Model)
	FfiDestroyerOptionalString{}.Destroy(e.BaseUrl)
}

// Any OpenAI-compatible server, for example a local `mlx_lm.server`, vLLM or
// llama.cpp server. Set `fine_tuned` when it serves Waylingo's fine-tuned
// parser model (it then gets the short prompt it was trained with).
type LlmBackendOpenAiCompatible struct {
	BaseUrl   string
	Model     string
	FineTuned bool
}

func (e LlmBackendOpenAiCompatible) Destroy() {
	FfiDestroyerString{}.Destroy(e.BaseUrl)
	FfiDestroyerString{}.Destroy(e.Model)
	FfiDestroyerBool{}.Destroy(e.FineTuned)
}

type FfiConverterLlmBackend struct{}

var FfiConverterLlmBackendINSTANCE = FfiConverterLlmBackend{}

func (c FfiConverterLlmBackend) Lift(rb RustBufferI) LlmBackend {
	return LiftFromRustBuffer[LlmBackend](c, rb)
}

func (c FfiConverterLlmBackend) Lower(value LlmBackend) C.RustBuffer {
	return LowerIntoRustBuffer[LlmBackend](c, value)
}

func (c FfiConverterLlmBackend) LowerExternal(value LlmBackend) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[LlmBackend](c, value))
}
func (FfiConverterLlmBackend) Read(reader io.Reader) LlmBackend {
	id := readInt32(reader)
	switch id {
	case 1:
		return LlmBackendAnthropic{
			FfiConverterOptionalStringINSTANCE.Read(reader),
			FfiConverterOptionalStringINSTANCE.Read(reader),
		}
	case 2:
		return LlmBackendOpenAi{
			FfiConverterStringINSTANCE.Read(reader),
			FfiConverterOptionalStringINSTANCE.Read(reader),
		}
	case 3:
		return LlmBackendGemini{
			FfiConverterStringINSTANCE.Read(reader),
			FfiConverterOptionalStringINSTANCE.Read(reader),
		}
	case 4:
		return LlmBackendOpenAiCompatible{
			FfiConverterStringINSTANCE.Read(reader),
			FfiConverterStringINSTANCE.Read(reader),
			FfiConverterBoolINSTANCE.Read(reader),
		}
	default:
		panic(fmt.Sprintf("invalid enum value %v in FfiConverterLlmBackend.Read()", id))
	}
}

func (FfiConverterLlmBackend) Write(writer io.Writer, value LlmBackend) {
	switch variant_value := value.(type) {
	case LlmBackendAnthropic:
		writeInt32(writer, 1)
		FfiConverterOptionalStringINSTANCE.Write(writer, variant_value.Model)
		FfiConverterOptionalStringINSTANCE.Write(writer, variant_value.BaseUrl)
	case LlmBackendOpenAi:
		writeInt32(writer, 2)
		FfiConverterStringINSTANCE.Write(writer, variant_value.Model)
		FfiConverterOptionalStringINSTANCE.Write(writer, variant_value.BaseUrl)
	case LlmBackendGemini:
		writeInt32(writer, 3)
		FfiConverterStringINSTANCE.Write(writer, variant_value.Model)
		FfiConverterOptionalStringINSTANCE.Write(writer, variant_value.BaseUrl)
	case LlmBackendOpenAiCompatible:
		writeInt32(writer, 4)
		FfiConverterStringINSTANCE.Write(writer, variant_value.BaseUrl)
		FfiConverterStringINSTANCE.Write(writer, variant_value.Model)
		FfiConverterBoolINSTANCE.Write(writer, variant_value.FineTuned)
	default:
		_ = variant_value
		panic(fmt.Sprintf("invalid enum value `%v` in FfiConverterLlmBackend.Write", value))
	}
}

type FfiDestroyerLlmBackend struct{}

func (_ FfiDestroyerLlmBackend) Destroy(value LlmBackend) {
	value.Destroy()
}

type LocationRole uint

const (
	LocationRoleOrigin      LocationRole = 1
	LocationRoleWaypoint    LocationRole = 2
	LocationRoleDestination LocationRole = 3
)

type FfiConverterLocationRole struct{}

var FfiConverterLocationRoleINSTANCE = FfiConverterLocationRole{}

func (c FfiConverterLocationRole) Lift(rb RustBufferI) LocationRole {
	return LiftFromRustBuffer[LocationRole](c, rb)
}

func (c FfiConverterLocationRole) Lower(value LocationRole) C.RustBuffer {
	return LowerIntoRustBuffer[LocationRole](c, value)
}

func (c FfiConverterLocationRole) LowerExternal(value LocationRole) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[LocationRole](c, value))
}
func (FfiConverterLocationRole) Read(reader io.Reader) LocationRole {
	id := readInt32(reader)
	return LocationRole(id)
}

func (FfiConverterLocationRole) Write(writer io.Writer, value LocationRole) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerLocationRole struct{}

func (_ FfiDestroyerLocationRole) Destroy(value LocationRole) {
}

// The map provider the app uses. One provider per app; no mixing.
type MapProvider uint

const (
	MapProviderTomtom MapProvider = 1
	MapProviderHere   MapProvider = 2
)

type FfiConverterMapProvider struct{}

var FfiConverterMapProviderINSTANCE = FfiConverterMapProvider{}

func (c FfiConverterMapProvider) Lift(rb RustBufferI) MapProvider {
	return LiftFromRustBuffer[MapProvider](c, rb)
}

func (c FfiConverterMapProvider) Lower(value MapProvider) C.RustBuffer {
	return LowerIntoRustBuffer[MapProvider](c, value)
}

func (c FfiConverterMapProvider) LowerExternal(value MapProvider) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[MapProvider](c, value))
}
func (FfiConverterMapProvider) Read(reader io.Reader) MapProvider {
	id := readInt32(reader)
	return MapProvider(id)
}

func (FfiConverterMapProvider) Write(writer io.Writer, value MapProvider) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerMapProvider struct{}

func (_ FfiDestroyerMapProvider) Destroy(value MapProvider) {
}

type ParseStatus uint

const (
	// The request was understood; `plan_json` is set.
	ParseStatusParsed ParseStatus = 1
	// No plan; see `error_code` and `error_message`.
	ParseStatusFailed ParseStatus = 2
)

type FfiConverterParseStatus struct{}

var FfiConverterParseStatusINSTANCE = FfiConverterParseStatus{}

func (c FfiConverterParseStatus) Lift(rb RustBufferI) ParseStatus {
	return LiftFromRustBuffer[ParseStatus](c, rb)
}

func (c FfiConverterParseStatus) Lower(value ParseStatus) C.RustBuffer {
	return LowerIntoRustBuffer[ParseStatus](c, value)
}

func (c FfiConverterParseStatus) LowerExternal(value ParseStatus) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[ParseStatus](c, value))
}
func (FfiConverterParseStatus) Read(reader io.Reader) ParseStatus {
	id := readInt32(reader)
	return ParseStatus(id)
}

func (FfiConverterParseStatus) Write(writer io.Writer, value ParseStatus) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerParseStatus struct{}

func (_ FfiDestroyerParseStatus) Destroy(value ParseStatus) {
}

type StopPick interface {
	Destroy()
}

// The pick, an alternative, or (for a skipped stop) one of its options.
type StopPickPlace struct {
	ProviderPlaceId string
}

func (e StopPickPlace) Destroy() {
	FfiDestroyerString{}.Destroy(e.ProviderPlaceId)
}

// Leave this stop out.
type StopPickSkip struct {
}

func (e StopPickSkip) Destroy() {
}

type FfiConverterStopPick struct{}

var FfiConverterStopPickINSTANCE = FfiConverterStopPick{}

func (c FfiConverterStopPick) Lift(rb RustBufferI) StopPick {
	return LiftFromRustBuffer[StopPick](c, rb)
}

func (c FfiConverterStopPick) Lower(value StopPick) C.RustBuffer {
	return LowerIntoRustBuffer[StopPick](c, value)
}

func (c FfiConverterStopPick) LowerExternal(value StopPick) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[StopPick](c, value))
}
func (FfiConverterStopPick) Read(reader io.Reader) StopPick {
	id := readInt32(reader)
	switch id {
	case 1:
		return StopPickPlace{
			FfiConverterStringINSTANCE.Read(reader),
		}
	case 2:
		return StopPickSkip{}
	default:
		panic(fmt.Sprintf("invalid enum value %v in FfiConverterStopPick.Read()", id))
	}
}

func (FfiConverterStopPick) Write(writer io.Writer, value StopPick) {
	switch variant_value := value.(type) {
	case StopPickPlace:
		writeInt32(writer, 1)
		FfiConverterStringINSTANCE.Write(writer, variant_value.ProviderPlaceId)
	case StopPickSkip:
		writeInt32(writer, 2)
	default:
		_ = variant_value
		panic(fmt.Sprintf("invalid enum value `%v` in FfiConverterStopPick.Write", value))
	}
}

type FfiDestroyerStopPick struct{}

func (_ FfiDestroyerStopPick) Destroy(value StopPick) {
	value.Destroy()
}

type TripStatus uint

const (
	// The route was made and every requested stop was found (a trip may have
	// no stops).
	TripStatusComplete TripStatus = 1
	// The route was made, but some stops were not found (see `unresolved`).
	TripStatusPartial TripStatus = 2
	// No usable result; see `error_code` and `error_message`.
	TripStatusFailed TripStatus = 3
)

type FfiConverterTripStatus struct{}

var FfiConverterTripStatusINSTANCE = FfiConverterTripStatus{}

func (c FfiConverterTripStatus) Lift(rb RustBufferI) TripStatus {
	return LiftFromRustBuffer[TripStatus](c, rb)
}

func (c FfiConverterTripStatus) Lower(value TripStatus) C.RustBuffer {
	return LowerIntoRustBuffer[TripStatus](c, value)
}

func (c FfiConverterTripStatus) LowerExternal(value TripStatus) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[TripStatus](c, value))
}
func (FfiConverterTripStatus) Read(reader io.Reader) TripStatus {
	id := readInt32(reader)
	return TripStatus(id)
}

func (FfiConverterTripStatus) Write(writer io.Writer, value TripStatus) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerTripStatus struct{}

func (_ FfiDestroyerTripStatus) Destroy(value TripStatus) {
}

// Why a stop has no place.
type UnresolvedReason uint

const (
	// Nothing matched within the detour limit (or every match serves another stop).
	UnresolvedReasonNoCandidates UnresolvedReason = 1
	// The end user left this stop out.
	UnresolvedReasonSkippedByUser UnresolvedReason = 2
	// The map call budget ran out before this stop was searched.
	UnresolvedReasonSkippedBudget UnresolvedReason = 3
	// The anchor cannot be placed on this route (for example, the route is shorter
	// than the interval).
	UnresolvedReasonUnsupported UnresolvedReason = 4
	// The map provider failed for this search; see `error_code`.
	UnresolvedReasonProviderError UnresolvedReason = 5
	// The search did not run.
	UnresolvedReasonNotSearched UnresolvedReason = 6
)

type FfiConverterUnresolvedReason struct{}

var FfiConverterUnresolvedReasonINSTANCE = FfiConverterUnresolvedReason{}

func (c FfiConverterUnresolvedReason) Lift(rb RustBufferI) UnresolvedReason {
	return LiftFromRustBuffer[UnresolvedReason](c, rb)
}

func (c FfiConverterUnresolvedReason) Lower(value UnresolvedReason) C.RustBuffer {
	return LowerIntoRustBuffer[UnresolvedReason](c, value)
}

func (c FfiConverterUnresolvedReason) LowerExternal(value UnresolvedReason) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[UnresolvedReason](c, value))
}
func (FfiConverterUnresolvedReason) Read(reader io.Reader) UnresolvedReason {
	id := readInt32(reader)
	return UnresolvedReason(id)
}

func (FfiConverterUnresolvedReason) Write(writer io.Writer, value UnresolvedReason) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerUnresolvedReason struct{}

func (_ FfiDestroyerUnresolvedReason) Destroy(value UnresolvedReason) {
}

type UserChoice uint

const (
	// The pick is the place the end user chose.
	UserChoiceChosen UserChoice = 1
	// The end user's earlier choice was not found again; the best match is used.
	UserChoiceDropped UserChoice = 2
)

type FfiConverterUserChoice struct{}

var FfiConverterUserChoiceINSTANCE = FfiConverterUserChoice{}

func (c FfiConverterUserChoice) Lift(rb RustBufferI) UserChoice {
	return LiftFromRustBuffer[UserChoice](c, rb)
}

func (c FfiConverterUserChoice) Lower(value UserChoice) C.RustBuffer {
	return LowerIntoRustBuffer[UserChoice](c, value)
}

func (c FfiConverterUserChoice) LowerExternal(value UserChoice) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[UserChoice](c, value))
}
func (FfiConverterUserChoice) Read(reader io.Reader) UserChoice {
	id := readInt32(reader)
	return UserChoice(id)
}

func (FfiConverterUserChoice) Write(writer io.Writer, value UserChoice) {
	writeInt32(writer, int32(value))
}

type FfiDestroyerUserChoice struct{}

func (_ FfiDestroyerUserChoice) Destroy(value UserChoice) {
}

// Each variant carries a `detail` (not `message`, which would clash with the
// built-in `message` of Kotlin and Java exceptions).
type WaylingoError struct {
	err error
}

// Convenience method to turn *WaylingoError into error
// Avoiding treating nil pointer as non nil error interface
func (err *WaylingoError) AsError() error {
	if err == nil {
		return nil
	} else {
		return err
	}
}

func (err WaylingoError) Error() string {
	return fmt.Sprintf("WaylingoError: %s", err.err.Error())
}

func (err WaylingoError) Unwrap() error {
	return err.err
}

// Err* are used for checking error type with `errors.Is`
var ErrWaylingoErrorInvalidConfig = fmt.Errorf("WaylingoErrorInvalidConfig")
var ErrWaylingoErrorInvalidRequest = fmt.Errorf("WaylingoErrorInvalidRequest")
var ErrWaylingoErrorIncompatibleResult = fmt.Errorf("WaylingoErrorIncompatibleResult")
var ErrWaylingoErrorUnknownChoice = fmt.Errorf("WaylingoErrorUnknownChoice")
var ErrWaylingoErrorTimeout = fmt.Errorf("WaylingoErrorTimeout")
var ErrWaylingoErrorInternal = fmt.Errorf("WaylingoErrorInternal")

// Variant structs
// The configuration is unusable (for example, a missing model name).
type WaylingoErrorInvalidConfig struct {
	Detail string
}

// The configuration is unusable (for example, a missing model name).
func NewWaylingoErrorInvalidConfig(
	detail string,
) *WaylingoError {
	return &WaylingoError{err: &WaylingoErrorInvalidConfig{
		Detail: detail}}
}

func (e WaylingoErrorInvalidConfig) destroy() {
	FfiDestroyerString{}.Destroy(e.Detail)
}

func (err WaylingoErrorInvalidConfig) Error() string {
	return fmt.Sprint("InvalidConfig",
		": ",

		"Detail=",
		err.Detail,
	)
}

func (self WaylingoErrorInvalidConfig) Is(target error) bool {
	return target == ErrWaylingoErrorInvalidConfig
}

// The request is unusable (empty or too long, settings out of range).
type WaylingoErrorInvalidRequest struct {
	Detail string
}

// The request is unusable (empty or too long, settings out of range).
func NewWaylingoErrorInvalidRequest(
	detail string,
) *WaylingoError {
	return &WaylingoError{err: &WaylingoErrorInvalidRequest{
		Detail: detail}}
}

func (e WaylingoErrorInvalidRequest) destroy() {
	FfiDestroyerString{}.Destroy(e.Detail)
}

func (err WaylingoErrorInvalidRequest) Error() string {
	return fmt.Sprint("InvalidRequest",
		": ",

		"Detail=",
		err.Detail,
	)
}

func (self WaylingoErrorInvalidRequest) Is(target error) bool {
	return target == ErrWaylingoErrorInvalidRequest
}

// The previous result cannot be continued (not a Waylingo result, another
// version or provider, not signed by this engine, no plan).
type WaylingoErrorIncompatibleResult struct {
	Detail string
}

// The previous result cannot be continued (not a Waylingo result, another
// version or provider, not signed by this engine, no plan).
func NewWaylingoErrorIncompatibleResult(
	detail string,
) *WaylingoError {
	return &WaylingoError{err: &WaylingoErrorIncompatibleResult{
		Detail: detail}}
}

func (e WaylingoErrorIncompatibleResult) destroy() {
	FfiDestroyerString{}.Destroy(e.Detail)
}

func (err WaylingoErrorIncompatibleResult) Error() string {
	return fmt.Sprint("IncompatibleResult",
		": ",

		"Detail=",
		err.Detail,
	)
}

func (self WaylingoErrorIncompatibleResult) Is(target error) bool {
	return target == ErrWaylingoErrorIncompatibleResult
}

// A choice names a stop, place or candidate that the result did not offer.
type WaylingoErrorUnknownChoice struct {
	Detail string
}

// A choice names a stop, place or candidate that the result did not offer.
func NewWaylingoErrorUnknownChoice(
	detail string,
) *WaylingoError {
	return &WaylingoError{err: &WaylingoErrorUnknownChoice{
		Detail: detail}}
}

func (e WaylingoErrorUnknownChoice) destroy() {
	FfiDestroyerString{}.Destroy(e.Detail)
}

func (err WaylingoErrorUnknownChoice) Error() string {
	return fmt.Sprint("UnknownChoice",
		": ",

		"Detail=",
		err.Detail,
	)
}

func (self WaylingoErrorUnknownChoice) Is(target error) bool {
	return target == ErrWaylingoErrorUnknownChoice
}

// The query did not finish within the configured time.
type WaylingoErrorTimeout struct {
	Detail string
}

// The query did not finish within the configured time.
func NewWaylingoErrorTimeout(
	detail string,
) *WaylingoError {
	return &WaylingoError{err: &WaylingoErrorTimeout{
		Detail: detail}}
}

func (e WaylingoErrorTimeout) destroy() {
	FfiDestroyerString{}.Destroy(e.Detail)
}

func (err WaylingoErrorTimeout) Error() string {
	return fmt.Sprint("Timeout",
		": ",

		"Detail=",
		err.Detail,
	)
}

func (self WaylingoErrorTimeout) Is(target error) bool {
	return target == ErrWaylingoErrorTimeout
}

// A bug or an unexpected failure inside Waylingo.
type WaylingoErrorInternal struct {
	Detail string
}

// A bug or an unexpected failure inside Waylingo.
func NewWaylingoErrorInternal(
	detail string,
) *WaylingoError {
	return &WaylingoError{err: &WaylingoErrorInternal{
		Detail: detail}}
}

func (e WaylingoErrorInternal) destroy() {
	FfiDestroyerString{}.Destroy(e.Detail)
}

func (err WaylingoErrorInternal) Error() string {
	return fmt.Sprint("Internal",
		": ",

		"Detail=",
		err.Detail,
	)
}

func (self WaylingoErrorInternal) Is(target error) bool {
	return target == ErrWaylingoErrorInternal
}

type FfiConverterWaylingoError struct{}

var FfiConverterWaylingoErrorINSTANCE = FfiConverterWaylingoError{}

func (c FfiConverterWaylingoError) Lift(eb RustBufferI) *WaylingoError {
	return LiftFromRustBuffer[*WaylingoError](c, eb)
}

func (c FfiConverterWaylingoError) Lower(value *WaylingoError) C.RustBuffer {
	return LowerIntoRustBuffer[*WaylingoError](c, value)
}

func (c FfiConverterWaylingoError) LowerExternal(value *WaylingoError) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*WaylingoError](c, value))
}

func (c FfiConverterWaylingoError) Read(reader io.Reader) *WaylingoError {
	errorID := readUint32(reader)

	switch errorID {
	case 1:
		return &WaylingoError{&WaylingoErrorInvalidConfig{
			Detail: FfiConverterStringINSTANCE.Read(reader),
		}}
	case 2:
		return &WaylingoError{&WaylingoErrorInvalidRequest{
			Detail: FfiConverterStringINSTANCE.Read(reader),
		}}
	case 3:
		return &WaylingoError{&WaylingoErrorIncompatibleResult{
			Detail: FfiConverterStringINSTANCE.Read(reader),
		}}
	case 4:
		return &WaylingoError{&WaylingoErrorUnknownChoice{
			Detail: FfiConverterStringINSTANCE.Read(reader),
		}}
	case 5:
		return &WaylingoError{&WaylingoErrorTimeout{
			Detail: FfiConverterStringINSTANCE.Read(reader),
		}}
	case 6:
		return &WaylingoError{&WaylingoErrorInternal{
			Detail: FfiConverterStringINSTANCE.Read(reader),
		}}
	default:
		panic(fmt.Sprintf("Unknown error code %d in FfiConverterWaylingoError.Read()", errorID))
	}
}

func (c FfiConverterWaylingoError) Write(writer io.Writer, value *WaylingoError) {
	switch variantValue := value.err.(type) {
	case *WaylingoErrorInvalidConfig:
		writeInt32(writer, 1)
		FfiConverterStringINSTANCE.Write(writer, variantValue.Detail)
	case *WaylingoErrorInvalidRequest:
		writeInt32(writer, 2)
		FfiConverterStringINSTANCE.Write(writer, variantValue.Detail)
	case *WaylingoErrorIncompatibleResult:
		writeInt32(writer, 3)
		FfiConverterStringINSTANCE.Write(writer, variantValue.Detail)
	case *WaylingoErrorUnknownChoice:
		writeInt32(writer, 4)
		FfiConverterStringINSTANCE.Write(writer, variantValue.Detail)
	case *WaylingoErrorTimeout:
		writeInt32(writer, 5)
		FfiConverterStringINSTANCE.Write(writer, variantValue.Detail)
	case *WaylingoErrorInternal:
		writeInt32(writer, 6)
		FfiConverterStringINSTANCE.Write(writer, variantValue.Detail)
	default:
		_ = variantValue
		panic(fmt.Sprintf("invalid error value `%v` in FfiConverterWaylingoError.Write", value))
	}
}

type FfiDestroyerWaylingoError struct{}

func (_ FfiDestroyerWaylingoError) Destroy(value *WaylingoError) {
	switch variantValue := value.err.(type) {
	case WaylingoErrorInvalidConfig:
		variantValue.destroy()
	case WaylingoErrorInvalidRequest:
		variantValue.destroy()
	case WaylingoErrorIncompatibleResult:
		variantValue.destroy()
	case WaylingoErrorUnknownChoice:
		variantValue.destroy()
	case WaylingoErrorTimeout:
		variantValue.destroy()
	case WaylingoErrorInternal:
		variantValue.destroy()
	default:
		_ = variantValue
		panic(fmt.Sprintf("invalid error value `%v` in FfiDestroyerWaylingoError.Destroy", value))
	}
}

type FfiConverterOptionalUint8 struct{}

var FfiConverterOptionalUint8INSTANCE = FfiConverterOptionalUint8{}

func (c FfiConverterOptionalUint8) Lift(rb RustBufferI) *uint8 {
	return LiftFromRustBuffer[*uint8](c, rb)
}

func (_ FfiConverterOptionalUint8) Read(reader io.Reader) *uint8 {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterUint8INSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalUint8) Lower(value *uint8) C.RustBuffer {
	return LowerIntoRustBuffer[*uint8](c, value)
}

func (c FfiConverterOptionalUint8) LowerExternal(value *uint8) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*uint8](c, value))
}

func (_ FfiConverterOptionalUint8) Write(writer io.Writer, value *uint8) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterUint8INSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalUint8 struct{}

func (_ FfiDestroyerOptionalUint8) Destroy(value *uint8) {
	if value != nil {
		FfiDestroyerUint8{}.Destroy(*value)
	}
}

type FfiConverterOptionalUint32 struct{}

var FfiConverterOptionalUint32INSTANCE = FfiConverterOptionalUint32{}

func (c FfiConverterOptionalUint32) Lift(rb RustBufferI) *uint32 {
	return LiftFromRustBuffer[*uint32](c, rb)
}

func (_ FfiConverterOptionalUint32) Read(reader io.Reader) *uint32 {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterUint32INSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalUint32) Lower(value *uint32) C.RustBuffer {
	return LowerIntoRustBuffer[*uint32](c, value)
}

func (c FfiConverterOptionalUint32) LowerExternal(value *uint32) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*uint32](c, value))
}

func (_ FfiConverterOptionalUint32) Write(writer io.Writer, value *uint32) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterUint32INSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalUint32 struct{}

func (_ FfiDestroyerOptionalUint32) Destroy(value *uint32) {
	if value != nil {
		FfiDestroyerUint32{}.Destroy(*value)
	}
}

type FfiConverterOptionalFloat64 struct{}

var FfiConverterOptionalFloat64INSTANCE = FfiConverterOptionalFloat64{}

func (c FfiConverterOptionalFloat64) Lift(rb RustBufferI) *float64 {
	return LiftFromRustBuffer[*float64](c, rb)
}

func (_ FfiConverterOptionalFloat64) Read(reader io.Reader) *float64 {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterFloat64INSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalFloat64) Lower(value *float64) C.RustBuffer {
	return LowerIntoRustBuffer[*float64](c, value)
}

func (c FfiConverterOptionalFloat64) LowerExternal(value *float64) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*float64](c, value))
}

func (_ FfiConverterOptionalFloat64) Write(writer io.Writer, value *float64) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterFloat64INSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalFloat64 struct{}

func (_ FfiDestroyerOptionalFloat64) Destroy(value *float64) {
	if value != nil {
		FfiDestroyerFloat64{}.Destroy(*value)
	}
}

type FfiConverterOptionalBool struct{}

var FfiConverterOptionalBoolINSTANCE = FfiConverterOptionalBool{}

func (c FfiConverterOptionalBool) Lift(rb RustBufferI) *bool {
	return LiftFromRustBuffer[*bool](c, rb)
}

func (_ FfiConverterOptionalBool) Read(reader io.Reader) *bool {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterBoolINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalBool) Lower(value *bool) C.RustBuffer {
	return LowerIntoRustBuffer[*bool](c, value)
}

func (c FfiConverterOptionalBool) LowerExternal(value *bool) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*bool](c, value))
}

func (_ FfiConverterOptionalBool) Write(writer io.Writer, value *bool) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterBoolINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalBool struct{}

func (_ FfiDestroyerOptionalBool) Destroy(value *bool) {
	if value != nil {
		FfiDestroyerBool{}.Destroy(*value)
	}
}

type FfiConverterOptionalString struct{}

var FfiConverterOptionalStringINSTANCE = FfiConverterOptionalString{}

func (c FfiConverterOptionalString) Lift(rb RustBufferI) *string {
	return LiftFromRustBuffer[*string](c, rb)
}

func (_ FfiConverterOptionalString) Read(reader io.Reader) *string {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterStringINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalString) Lower(value *string) C.RustBuffer {
	return LowerIntoRustBuffer[*string](c, value)
}

func (c FfiConverterOptionalString) LowerExternal(value *string) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*string](c, value))
}

func (_ FfiConverterOptionalString) Write(writer io.Writer, value *string) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterStringINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalString struct{}

func (_ FfiDestroyerOptionalString) Destroy(value *string) {
	if value != nil {
		FfiDestroyerString{}.Destroy(*value)
	}
}

type FfiConverterOptionalBytes struct{}

var FfiConverterOptionalBytesINSTANCE = FfiConverterOptionalBytes{}

func (c FfiConverterOptionalBytes) Lift(rb RustBufferI) *[]byte {
	return LiftFromRustBuffer[*[]byte](c, rb)
}

func (_ FfiConverterOptionalBytes) Read(reader io.Reader) *[]byte {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterBytesINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalBytes) Lower(value *[]byte) C.RustBuffer {
	return LowerIntoRustBuffer[*[]byte](c, value)
}

func (c FfiConverterOptionalBytes) LowerExternal(value *[]byte) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*[]byte](c, value))
}

func (_ FfiConverterOptionalBytes) Write(writer io.Writer, value *[]byte) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterBytesINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalBytes struct{}

func (_ FfiDestroyerOptionalBytes) Destroy(value *[]byte) {
	if value != nil {
		FfiDestroyerBytes{}.Destroy(*value)
	}
}

type FfiConverterOptionalEvSpec struct{}

var FfiConverterOptionalEvSpecINSTANCE = FfiConverterOptionalEvSpec{}

func (c FfiConverterOptionalEvSpec) Lift(rb RustBufferI) *EvSpec {
	return LiftFromRustBuffer[*EvSpec](c, rb)
}

func (_ FfiConverterOptionalEvSpec) Read(reader io.Reader) *EvSpec {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterEvSpecINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalEvSpec) Lower(value *EvSpec) C.RustBuffer {
	return LowerIntoRustBuffer[*EvSpec](c, value)
}

func (c FfiConverterOptionalEvSpec) LowerExternal(value *EvSpec) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*EvSpec](c, value))
}

func (_ FfiConverterOptionalEvSpec) Write(writer io.Writer, value *EvSpec) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterEvSpecINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalEvSpec struct{}

func (_ FfiDestroyerOptionalEvSpec) Destroy(value *EvSpec) {
	if value != nil {
		FfiDestroyerEvSpec{}.Destroy(*value)
	}
}

type FfiConverterOptionalLatLng struct{}

var FfiConverterOptionalLatLngINSTANCE = FfiConverterOptionalLatLng{}

func (c FfiConverterOptionalLatLng) Lift(rb RustBufferI) *LatLng {
	return LiftFromRustBuffer[*LatLng](c, rb)
}

func (_ FfiConverterOptionalLatLng) Read(reader io.Reader) *LatLng {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterLatLngINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalLatLng) Lower(value *LatLng) C.RustBuffer {
	return LowerIntoRustBuffer[*LatLng](c, value)
}

func (c FfiConverterOptionalLatLng) LowerExternal(value *LatLng) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*LatLng](c, value))
}

func (_ FfiConverterOptionalLatLng) Write(writer io.Writer, value *LatLng) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterLatLngINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalLatLng struct{}

func (_ FfiDestroyerOptionalLatLng) Destroy(value *LatLng) {
	if value != nil {
		FfiDestroyerLatLng{}.Destroy(*value)
	}
}

type FfiConverterOptionalSearchSettings struct{}

var FfiConverterOptionalSearchSettingsINSTANCE = FfiConverterOptionalSearchSettings{}

func (c FfiConverterOptionalSearchSettings) Lift(rb RustBufferI) *SearchSettings {
	return LiftFromRustBuffer[*SearchSettings](c, rb)
}

func (_ FfiConverterOptionalSearchSettings) Read(reader io.Reader) *SearchSettings {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterSearchSettingsINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalSearchSettings) Lower(value *SearchSettings) C.RustBuffer {
	return LowerIntoRustBuffer[*SearchSettings](c, value)
}

func (c FfiConverterOptionalSearchSettings) LowerExternal(value *SearchSettings) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*SearchSettings](c, value))
}

func (_ FfiConverterOptionalSearchSettings) Write(writer io.Writer, value *SearchSettings) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterSearchSettingsINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalSearchSettings struct{}

func (_ FfiDestroyerOptionalSearchSettings) Destroy(value *SearchSettings) {
	if value != nil {
		FfiDestroyerSearchSettings{}.Destroy(*value)
	}
}

type FfiConverterOptionalErrorCode struct{}

var FfiConverterOptionalErrorCodeINSTANCE = FfiConverterOptionalErrorCode{}

func (c FfiConverterOptionalErrorCode) Lift(rb RustBufferI) *ErrorCode {
	return LiftFromRustBuffer[*ErrorCode](c, rb)
}

func (_ FfiConverterOptionalErrorCode) Read(reader io.Reader) *ErrorCode {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterErrorCodeINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalErrorCode) Lower(value *ErrorCode) C.RustBuffer {
	return LowerIntoRustBuffer[*ErrorCode](c, value)
}

func (c FfiConverterOptionalErrorCode) LowerExternal(value *ErrorCode) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*ErrorCode](c, value))
}

func (_ FfiConverterOptionalErrorCode) Write(writer io.Writer, value *ErrorCode) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterErrorCodeINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalErrorCode struct{}

func (_ FfiDestroyerOptionalErrorCode) Destroy(value *ErrorCode) {
	if value != nil {
		FfiDestroyerErrorCode{}.Destroy(*value)
	}
}

type FfiConverterOptionalUserChoice struct{}

var FfiConverterOptionalUserChoiceINSTANCE = FfiConverterOptionalUserChoice{}

func (c FfiConverterOptionalUserChoice) Lift(rb RustBufferI) *UserChoice {
	return LiftFromRustBuffer[*UserChoice](c, rb)
}

func (_ FfiConverterOptionalUserChoice) Read(reader io.Reader) *UserChoice {
	if readInt8(reader) == 0 {
		return nil
	}
	temp := FfiConverterUserChoiceINSTANCE.Read(reader)
	return &temp
}

func (c FfiConverterOptionalUserChoice) Lower(value *UserChoice) C.RustBuffer {
	return LowerIntoRustBuffer[*UserChoice](c, value)
}

func (c FfiConverterOptionalUserChoice) LowerExternal(value *UserChoice) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[*UserChoice](c, value))
}

func (_ FfiConverterOptionalUserChoice) Write(writer io.Writer, value *UserChoice) {
	if value == nil {
		writeInt8(writer, 0)
	} else {
		writeInt8(writer, 1)
		FfiConverterUserChoiceINSTANCE.Write(writer, *value)
	}
}

type FfiDestroyerOptionalUserChoice struct{}

func (_ FfiDestroyerOptionalUserChoice) Destroy(value *UserChoice) {
	if value != nil {
		FfiDestroyerUserChoice{}.Destroy(*value)
	}
}

type FfiConverterSequenceString struct{}

var FfiConverterSequenceStringINSTANCE = FfiConverterSequenceString{}

func (c FfiConverterSequenceString) Lift(rb RustBufferI) []string {
	return LiftFromRustBuffer[[]string](c, rb)
}

func (c FfiConverterSequenceString) Read(reader io.Reader) []string {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]string, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterStringINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceString) Lower(value []string) C.RustBuffer {
	return LowerIntoRustBuffer[[]string](c, value)
}

func (c FfiConverterSequenceString) LowerExternal(value []string) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]string](c, value))
}

func (c FfiConverterSequenceString) Write(writer io.Writer, value []string) {
	if len(value) > math.MaxInt32 {
		panic("[]string is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterStringINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceString struct{}

func (FfiDestroyerSequenceString) Destroy(sequence []string) {
	for _, value := range sequence {
		FfiDestroyerString{}.Destroy(value)
	}
}

type FfiConverterSequenceCandidate struct{}

var FfiConverterSequenceCandidateINSTANCE = FfiConverterSequenceCandidate{}

func (c FfiConverterSequenceCandidate) Lift(rb RustBufferI) []Candidate {
	return LiftFromRustBuffer[[]Candidate](c, rb)
}

func (c FfiConverterSequenceCandidate) Read(reader io.Reader) []Candidate {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]Candidate, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterCandidateINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceCandidate) Lower(value []Candidate) C.RustBuffer {
	return LowerIntoRustBuffer[[]Candidate](c, value)
}

func (c FfiConverterSequenceCandidate) LowerExternal(value []Candidate) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]Candidate](c, value))
}

func (c FfiConverterSequenceCandidate) Write(writer io.Writer, value []Candidate) {
	if len(value) > math.MaxInt32 {
		panic("[]Candidate is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterCandidateINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceCandidate struct{}

func (FfiDestroyerSequenceCandidate) Destroy(sequence []Candidate) {
	for _, value := range sequence {
		FfiDestroyerCandidate{}.Destroy(value)
	}
}

type FfiConverterSequenceLocation struct{}

var FfiConverterSequenceLocationINSTANCE = FfiConverterSequenceLocation{}

func (c FfiConverterSequenceLocation) Lift(rb RustBufferI) []Location {
	return LiftFromRustBuffer[[]Location](c, rb)
}

func (c FfiConverterSequenceLocation) Read(reader io.Reader) []Location {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]Location, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterLocationINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceLocation) Lower(value []Location) C.RustBuffer {
	return LowerIntoRustBuffer[[]Location](c, value)
}

func (c FfiConverterSequenceLocation) LowerExternal(value []Location) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]Location](c, value))
}

func (c FfiConverterSequenceLocation) Write(writer io.Writer, value []Location) {
	if len(value) > math.MaxInt32 {
		panic("[]Location is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterLocationINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceLocation struct{}

func (FfiDestroyerSequenceLocation) Destroy(sequence []Location) {
	for _, value := range sequence {
		FfiDestroyerLocation{}.Destroy(value)
	}
}

type FfiConverterSequenceLocationChoice struct{}

var FfiConverterSequenceLocationChoiceINSTANCE = FfiConverterSequenceLocationChoice{}

func (c FfiConverterSequenceLocationChoice) Lift(rb RustBufferI) []LocationChoice {
	return LiftFromRustBuffer[[]LocationChoice](c, rb)
}

func (c FfiConverterSequenceLocationChoice) Read(reader io.Reader) []LocationChoice {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]LocationChoice, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterLocationChoiceINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceLocationChoice) Lower(value []LocationChoice) C.RustBuffer {
	return LowerIntoRustBuffer[[]LocationChoice](c, value)
}

func (c FfiConverterSequenceLocationChoice) LowerExternal(value []LocationChoice) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]LocationChoice](c, value))
}

func (c FfiConverterSequenceLocationChoice) Write(writer io.Writer, value []LocationChoice) {
	if len(value) > math.MaxInt32 {
		panic("[]LocationChoice is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterLocationChoiceINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceLocationChoice struct{}

func (FfiDestroyerSequenceLocationChoice) Destroy(sequence []LocationChoice) {
	for _, value := range sequence {
		FfiDestroyerLocationChoice{}.Destroy(value)
	}
}

type FfiConverterSequencePlace struct{}

var FfiConverterSequencePlaceINSTANCE = FfiConverterSequencePlace{}

func (c FfiConverterSequencePlace) Lift(rb RustBufferI) []Place {
	return LiftFromRustBuffer[[]Place](c, rb)
}

func (c FfiConverterSequencePlace) Read(reader io.Reader) []Place {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]Place, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterPlaceINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequencePlace) Lower(value []Place) C.RustBuffer {
	return LowerIntoRustBuffer[[]Place](c, value)
}

func (c FfiConverterSequencePlace) LowerExternal(value []Place) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]Place](c, value))
}

func (c FfiConverterSequencePlace) Write(writer io.Writer, value []Place) {
	if len(value) > math.MaxInt32 {
		panic("[]Place is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterPlaceINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequencePlace struct{}

func (FfiDestroyerSequencePlace) Destroy(sequence []Place) {
	for _, value := range sequence {
		FfiDestroyerPlace{}.Destroy(value)
	}
}

type FfiConverterSequenceSavedPlace struct{}

var FfiConverterSequenceSavedPlaceINSTANCE = FfiConverterSequenceSavedPlace{}

func (c FfiConverterSequenceSavedPlace) Lift(rb RustBufferI) []SavedPlace {
	return LiftFromRustBuffer[[]SavedPlace](c, rb)
}

func (c FfiConverterSequenceSavedPlace) Read(reader io.Reader) []SavedPlace {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]SavedPlace, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterSavedPlaceINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceSavedPlace) Lower(value []SavedPlace) C.RustBuffer {
	return LowerIntoRustBuffer[[]SavedPlace](c, value)
}

func (c FfiConverterSequenceSavedPlace) LowerExternal(value []SavedPlace) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]SavedPlace](c, value))
}

func (c FfiConverterSequenceSavedPlace) Write(writer io.Writer, value []SavedPlace) {
	if len(value) > math.MaxInt32 {
		panic("[]SavedPlace is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterSavedPlaceINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceSavedPlace struct{}

func (FfiDestroyerSequenceSavedPlace) Destroy(sequence []SavedPlace) {
	for _, value := range sequence {
		FfiDestroyerSavedPlace{}.Destroy(value)
	}
}

type FfiConverterSequenceStop struct{}

var FfiConverterSequenceStopINSTANCE = FfiConverterSequenceStop{}

func (c FfiConverterSequenceStop) Lift(rb RustBufferI) []Stop {
	return LiftFromRustBuffer[[]Stop](c, rb)
}

func (c FfiConverterSequenceStop) Read(reader io.Reader) []Stop {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]Stop, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterStopINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceStop) Lower(value []Stop) C.RustBuffer {
	return LowerIntoRustBuffer[[]Stop](c, value)
}

func (c FfiConverterSequenceStop) LowerExternal(value []Stop) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]Stop](c, value))
}

func (c FfiConverterSequenceStop) Write(writer io.Writer, value []Stop) {
	if len(value) > math.MaxInt32 {
		panic("[]Stop is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterStopINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceStop struct{}

func (FfiDestroyerSequenceStop) Destroy(sequence []Stop) {
	for _, value := range sequence {
		FfiDestroyerStop{}.Destroy(value)
	}
}

type FfiConverterSequenceStopChoice struct{}

var FfiConverterSequenceStopChoiceINSTANCE = FfiConverterSequenceStopChoice{}

func (c FfiConverterSequenceStopChoice) Lift(rb RustBufferI) []StopChoice {
	return LiftFromRustBuffer[[]StopChoice](c, rb)
}

func (c FfiConverterSequenceStopChoice) Read(reader io.Reader) []StopChoice {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]StopChoice, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterStopChoiceINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceStopChoice) Lower(value []StopChoice) C.RustBuffer {
	return LowerIntoRustBuffer[[]StopChoice](c, value)
}

func (c FfiConverterSequenceStopChoice) LowerExternal(value []StopChoice) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]StopChoice](c, value))
}

func (c FfiConverterSequenceStopChoice) Write(writer io.Writer, value []StopChoice) {
	if len(value) > math.MaxInt32 {
		panic("[]StopChoice is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterStopChoiceINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceStopChoice struct{}

func (FfiDestroyerSequenceStopChoice) Destroy(sequence []StopChoice) {
	for _, value := range sequence {
		FfiDestroyerStopChoice{}.Destroy(value)
	}
}

type FfiConverterSequenceUnresolvedStop struct{}

var FfiConverterSequenceUnresolvedStopINSTANCE = FfiConverterSequenceUnresolvedStop{}

func (c FfiConverterSequenceUnresolvedStop) Lift(rb RustBufferI) []UnresolvedStop {
	return LiftFromRustBuffer[[]UnresolvedStop](c, rb)
}

func (c FfiConverterSequenceUnresolvedStop) Read(reader io.Reader) []UnresolvedStop {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]UnresolvedStop, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterUnresolvedStopINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceUnresolvedStop) Lower(value []UnresolvedStop) C.RustBuffer {
	return LowerIntoRustBuffer[[]UnresolvedStop](c, value)
}

func (c FfiConverterSequenceUnresolvedStop) LowerExternal(value []UnresolvedStop) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]UnresolvedStop](c, value))
}

func (c FfiConverterSequenceUnresolvedStop) Write(writer io.Writer, value []UnresolvedStop) {
	if len(value) > math.MaxInt32 {
		panic("[]UnresolvedStop is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterUnresolvedStopINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceUnresolvedStop struct{}

func (FfiDestroyerSequenceUnresolvedStop) Destroy(sequence []UnresolvedStop) {
	for _, value := range sequence {
		FfiDestroyerUnresolvedStop{}.Destroy(value)
	}
}

type FfiConverterSequenceAvoidKind struct{}

var FfiConverterSequenceAvoidKindINSTANCE = FfiConverterSequenceAvoidKind{}

func (c FfiConverterSequenceAvoidKind) Lift(rb RustBufferI) []AvoidKind {
	return LiftFromRustBuffer[[]AvoidKind](c, rb)
}

func (c FfiConverterSequenceAvoidKind) Read(reader io.Reader) []AvoidKind {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]AvoidKind, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterAvoidKindINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceAvoidKind) Lower(value []AvoidKind) C.RustBuffer {
	return LowerIntoRustBuffer[[]AvoidKind](c, value)
}

func (c FfiConverterSequenceAvoidKind) LowerExternal(value []AvoidKind) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]AvoidKind](c, value))
}

func (c FfiConverterSequenceAvoidKind) Write(writer io.Writer, value []AvoidKind) {
	if len(value) > math.MaxInt32 {
		panic("[]AvoidKind is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterAvoidKindINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceAvoidKind struct{}

func (FfiDestroyerSequenceAvoidKind) Destroy(sequence []AvoidKind) {
	for _, value := range sequence {
		FfiDestroyerAvoidKind{}.Destroy(value)
	}
}

type FfiConverterSequenceConnectorKind struct{}

var FfiConverterSequenceConnectorKindINSTANCE = FfiConverterSequenceConnectorKind{}

func (c FfiConverterSequenceConnectorKind) Lift(rb RustBufferI) []ConnectorKind {
	return LiftFromRustBuffer[[]ConnectorKind](c, rb)
}

func (c FfiConverterSequenceConnectorKind) Read(reader io.Reader) []ConnectorKind {
	length := readInt32(reader)
	if length == 0 {
		return nil
	}
	result := make([]ConnectorKind, 0, length)
	for i := int32(0); i < length; i++ {
		result = append(result, FfiConverterConnectorKindINSTANCE.Read(reader))
	}
	return result
}

func (c FfiConverterSequenceConnectorKind) Lower(value []ConnectorKind) C.RustBuffer {
	return LowerIntoRustBuffer[[]ConnectorKind](c, value)
}

func (c FfiConverterSequenceConnectorKind) LowerExternal(value []ConnectorKind) ExternalCRustBuffer {
	return RustBufferFromC(LowerIntoRustBuffer[[]ConnectorKind](c, value))
}

func (c FfiConverterSequenceConnectorKind) Write(writer io.Writer, value []ConnectorKind) {
	if len(value) > math.MaxInt32 {
		panic("[]ConnectorKind is too large to fit into Int32")
	}

	writeInt32(writer, int32(len(value)))
	for _, item := range value {
		FfiConverterConnectorKindINSTANCE.Write(writer, item)
	}
}

type FfiDestroyerSequenceConnectorKind struct{}

func (FfiDestroyerSequenceConnectorKind) Destroy(sequence []ConnectorKind) {
	for _, value := range sequence {
		FfiDestroyerConnectorKind{}.Destroy(value)
	}
}

const (
	uniffiRustFuturePollReady      int8 = 0
	uniffiRustFuturePollMaybeReady int8 = 1
)

type rustFuturePollFunc func(C.uint64_t, C.UniffiRustFutureContinuationCallback, C.uint64_t)
type rustFutureCompleteFunc[T any] func(C.uint64_t, *C.RustCallStatus) T
type rustFutureFreeFunc func(C.uint64_t)

//export waylingo_uniffiFutureContinuationCallback
func waylingo_uniffiFutureContinuationCallback(data C.uint64_t, pollResult C.int8_t) {
	h := cgo.Handle(uintptr(data))
	waiter := h.Value().(chan int8)
	waiter <- int8(pollResult)
}

func uniffiRustCallAsync[E any, T any, F any](
	errConverter BufReader[E],
	completeFunc rustFutureCompleteFunc[F],
	liftFunc func(F) T,
	rustFuture C.uint64_t,
	pollFunc rustFuturePollFunc,
	freeFunc rustFutureFreeFunc,
) (T, E) {
	defer freeFunc(rustFuture)

	pollResult := int8(-1)
	waiter := make(chan int8, 1)

	chanHandle := cgo.NewHandle(waiter)
	defer chanHandle.Delete()

	for pollResult != uniffiRustFuturePollReady {
		pollFunc(
			rustFuture,
			(C.UniffiRustFutureContinuationCallback)(C.waylingo_uniffiFutureContinuationCallback),
			C.uint64_t(chanHandle),
		)
		pollResult = <-waiter
	}

	var goValue T
	ffiValue, err := rustCallWithError(errConverter, func(status *C.RustCallStatus) F {
		return completeFunc(rustFuture, status)
	})
	if value := reflect.ValueOf(err); value.IsValid() && !value.IsZero() {
		return goValue, err
	}
	return liftFunc(ffiValue), err
}

//export waylingo_uniffiFreeGorutine
func waylingo_uniffiFreeGorutine(data C.uint64_t) {
	handle := cgo.Handle(uintptr(data))
	defer handle.Delete()

	guard := handle.Value().(chan struct{})
	guard <- struct{}{}
}

// The version of the Waylingo library.
func Version() string {
	return FfiConverterStringINSTANCE.Lift(rustCall(func(_uniffiStatus *C.RustCallStatus) RustBufferI {
		return GoRustBuffer{
			inner: C.uniffi_waylingo_ffi_fn_func_version(_uniffiStatus),
		}
	}))
}

// The same request may succeed later without any change: retry with backoff.
func IsRetryable(code ErrorCode) bool {
	return FfiConverterBoolINSTANCE.Lift(rustCall(func(_uniffiStatus *C.RustCallStatus) C.int8_t {
		return C.uniffi_waylingo_ffi_fn_func_is_retryable(FfiConverterErrorCodeINSTANCE.Lower(code), _uniffiStatus)
	}))
}

// The end user can fix it by saying more: rephrase, or name a place.
func NeedsUser(code ErrorCode) bool {
	return FfiConverterBoolINSTANCE.Lift(rustCall(func(_uniffiStatus *C.RustCallStatus) C.int8_t {
		return C.uniffi_waylingo_ffi_fn_func_needs_user(FfiConverterErrorCodeINSTANCE.Lower(code), _uniffiStatus)
	}))
}
