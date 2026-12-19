package stylus

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/internal/tracetypes"
	"github.com/tetratelabs/wazero/tracewriter"
)

// argsFunc reconstructs, from a host call's own operands, the `args` byte
// string Nitro's tracer records for that call, so the replay can compare
// what the program asked for with what the recorded program asked for. It
// runs BEFORE the recorded event is consumed and before any output is
// written into the guest's memory.
type argsFunc func(m api.Module, stack []uint64) []byte

// exportFunc reduces boilerplate for building Stylus host hooks. It
// reconstructs the call's arguments, matches the call against the next
// recorded event by name AND arguments (`StylusTrace.nextHostCall`), and
// forwards the matched event to fn, which replays its outputs.
//
// CTFS audit (mission goals #5/#6, /tmp/isonim-migration.txt section 1.60):
// when the recorded EVM trace does not line up with the wasm execution
// (mismatched event name or arguments, exhausted event list, memory-access
// failure) we previously panicked unconditionally with no breadcrumb in the
// .ct container.  Now we route the failure through register_special_event
// with EventKindError + a "stylus_trace_mismatch" / "stylus_host_panic"
// metadata tag before re-raising the panic, mirroring the EVM 1.39 / Cairo
// 1.50 / PolkaVM 1.55 / Miden 1.56 / TON 1.57 Error-routing pattern.  The
// recorder pipeline is responsible for finalising the partial trace before
// exit.
//
// A mismatch is a hard failure of the replay: the
// panic aborts the entrypoint, the trace state keeps the first failure, and
// the CLI reports it and exits non-zero.  Replaying the recorded outputs of
// a call the program did not make would hand it answers to a question it
// never asked.
func exportFunc(mb wazero.HostModuleBuilder, trace *StylusTrace, name string,
	requestArgs argsFunc,
	params, results []api.ValueType,
	fn func(m api.Module, stack []uint64, event evmEvent),
) wazero.HostModuleBuilder {
	// trace.errorRecord is set by exportSylusFunctions via the package-level
	// wiring below.  Capturing it on the closure here keeps the call sites
	// short while still routing failures through the recorder.
	record := trace.errorRecord
	return mb.NewFunctionBuilder().
		WithGoModuleFunction(api.GoModuleFunc(
			func(ctx context.Context, m api.Module, stack []uint64) {
				// Reading the operands can fault (a pointer outside
				// linear memory); that is the program's fault, recorded
				// as a host panic like a fault while writing outputs.
				var args []byte
				guardHostPanic(record, name, func() { args = requestArgs(m, stack) })

				event, err := trace.nextHostCall(name, args)
				if err != nil {
					record.RegisterRecordEvent(
						tracetypes.EventKindError,
						"stylus_trace_mismatch",
						fmt.Sprintf("hook %q: %v", name, err))
					panic(fmt.Sprint(err))
				}

				guardHostPanic(record, name, func() { fn(m, stack, event) })
			}),
			params, results,
		).Export(name)
}

// guardHostPanic runs body and converts a panic out of it (e.g. a wasm
// memory access failure inside readMemoryBytes/writeMemoryBytes) into an
// Error special-event before propagating it, so the .ct container records
// the failure point.
func guardHostPanic(record eventSink, name string, body func()) {
	defer func() {
		if r := recover(); r != nil {
			record.RegisterRecordEvent(
				tracetypes.EventKindError,
				"stylus_host_panic",
				fmt.Sprintf("hook %q: %v", name, r))
			panic(r)
		}
	}()
	body()
}

// The `args` layouts below are those of Nitro's tracer, which records every
// host I/O call with `trace!(name, env, [args...], [outs...])`. They were
// read from Nitro at commit b72783f5a8cccaf59884d78a1b1c1c0a073fa631:
// https://github.com/OffchainLabs/nitro/blob/b72783f5a8cccaf59884d78a1b1c1c0a073fa631/crates/wasm-libraries/user-host-trait/lib.rs
// (`be!` is a big-endian integer). Hooks that take no input record empty
// args. Layouts confirmed against recorded traces (codetracer
// test-programs/stylus_fund_tracker/evm_trace.json and
// src/db-backend/tests/fixtures/origin/stylus/simple_trivial_chain/evm_trace.json):
// read_args, write_result, storage_load_bytes32, storage_cache_bytes32,
// storage_flush_cache, native_keccak256, msg_reentrant, msg_value,
// pay_for_memory_grow. The others are read from the Nitro source above and
// no recorded trace in reach exercises them yet.

// noArgs is the reconstruction for hooks Nitro traces with `&[]`.
func noArgs(api.Module, []uint64) []byte { return []byte{} }

// memArgs copies n bytes of guest memory at ptr. It copies because
// wazero's Memory.Read returns a view, and the hook may overwrite the same
// bytes when it replays the outputs.
func memArgs(m api.Module, ptr, n uint64) []byte {
	return append([]byte{}, readMemoryBytes(m.Memory(), uint32(ptr), uint32(n))...)
}

// payForMemoryGrowArgs reconstructs the page count as a u32 (4 bytes), the
// width of the hostio's operand. Nitro's tracer records it narrower: the
// hostio takes `pages: u32` but narrows it with `let pages = pages as u16;`
// before `trace!("pay_for_memory_grow", self, be!(pages), &[])`, so the
// recording holds 2 bytes ("0x0000" in the recorded traces in reach).
// argsMatch accepts the 2-byte recording for the same value only, and a
// 4-byte recording by plain equality.
func payForMemoryGrowArgs(m api.Module, stack []uint64) []byte { return be32(stack[0]) }

// storageFlushCacheArgs is `[be!(clear as u8)]`: one byte. Nitro's wasm
// entry converts the i32 operand with `clear != 0` before the hostio sees
// it (crates/stylus/src/host.rs at the commit above), so any non-zero
// operand is recorded as 0x01, never as its low byte.
func storageFlushCacheArgs(_ api.Module, stack []uint64) []byte {
	if uint32(stack[0]) != 0 {
		return []byte{1}
	}
	return []byte{0}
}

func be32(v uint64) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

func be64(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}

func concatArgs(parts ...[]byte) []byte {
	out := []byte{}
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// eventSink is the whole of the recorder surface `internal/stylus`
// needs: a place to put EVM special events.  It exists so the package
// tolerates a nil recorder *throughout* rather than at the handful of
// call sites someone remembered to guard.
//
// `wazero run --stylus <trace> <module>` with no `--out-dir` (and no
// `CODETRACER_WASM_RECORDER_OUT_DIR`) configures no recorder at all, so
// `doRun` hands `stylus.Instantiate` a nil `tracewriter.TraceRecorder`.
// Every one of the 34 host hooks below then called a method on it.  The
// resulting nil dereference happened inside a wasm host call, where
// wazero's own recover turns it into a trap — so the process printed a
// Go stack trace, carried on to report a bogus "mismatched return
// result", and exited 0.  Recording is an *option*; running a Stylus
// module without it must simply not record.
type eventSink struct {
	rec tracewriter.TraceRecorder
}

// RegisterRecordEvent forwards to the recorder when there is one and is
// a no-op otherwise.  Same name and signature as the recorder method it
// stands in for, so the hook bodies read unchanged.
func (s eventSink) RegisterRecordEvent(kind tracetypes.RecordEventKind, metadata, content string) {
	if s.rec == nil {
		return
	}
	s.rec.RegisterRecordEvent(kind, metadata, content)
}

func exportSylusFunctions(mb wazero.HostModuleBuilder, trace *StylusTrace, recorder tracewriter.TraceRecorder) wazero.HostModuleBuilder {
	// Hand the recorder to the trace state so exportFunc can route panic /
	// trace-mismatch failures through register_special_event(Error, ...).
	// See exportFunc's docstring (CTFS audit, section 1.60) for context.
	record := eventSink{rec: recorder}
	trace.errorRecord = record
	result := mb
	result = exportReadArgs(result, trace, record)
	result = exportWriteResult(result, trace, record)
	result = exportReadReturnData(result, trace, record)
	result = exportCreate2(result, trace, record)
	result = exportCreate1(result, trace, record)
	result = exportAccountBalance(result, trace, record)
	result = exportAccountCode(result, trace, record)
	result = exportAccountCodeSize(result, trace, record)
	result = exportAccountCodehash(result, trace, record)
	result = exportReturnDataSize(result, trace, record)
	result = exportContractAddress(result, trace, record)
	result = exportMsgReentrant(result, trace, record)
	result = exportMsgSender(result, trace, record)
	result = exportMsgValue(result, trace, record)
	result = exportTxInkPrice(result, trace, record)
	result = exportTxGasPrice(result, trace, record)
	result = exportTxOrigin(result, trace, record)
	result = exportNativeKeccak256(result, trace, record)
	result = exportStorageCacheBytes32(result, trace, record)
	result = exportStorageLoadBytes32(result, trace, record)
	result = exportStorageFlushCache(result, trace, record)
	result = exportEmitLog(result, trace, record)
	result = exportCallContract(result, trace, record)
	result = exportDelegateCallContract(result, trace, record)
	result = exportStaticCallContract(result, trace, record)
	result = exportBlockBasefee(result, trace, record)
	result = exportChainid(result, trace, record)
	result = exportBlockCoinbase(result, trace, record)
	result = exportBlockGasLimit(result, trace, record)
	result = exportBlockNumber(result, trace, record)
	result = exportBlockTimestamp(result, trace, record)
	result = exportPayForMemoryGrow(result, trace, record)
	result = exportEvmGasLeft(result, trace, record)
	result = exportEvmInkLeft(result, trace, record)

	return result
}

// TODO: what happens when gas or ink runs out
// TODO: add record logs for events

func exportReadArgs(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "read_args",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "read_args", hexBytes(event.outs))
		})
}

func exportWriteResult(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "write_result",
		func(m api.Module, stack []uint64) []byte { return memArgs(m, stack[0], stack[1]) },
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			data := readMemoryBytes(mem, ptr, uint32(stack[1]))
			_ = event

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "write_result", hexBytes(data))
		})
}

func exportReadReturnData(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "read_return_data",
		func(m api.Module, stack []uint64) []byte { return concatArgs(be32(stack[1]), be32(stack[2])) },
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32},
		[]api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			destPtr := uint32(stack[0])
			writeMemoryBytes(mem, destPtr, event.outs)
			stack[0] = uint64(len(event.outs))

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "read_return_data", hexBytes(event.outs))
		})
}

func exportCreate2(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "create2",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[2], 32), memArgs(m, stack[3], 32), memArgs(m, stack[0], stack[1]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			codePtr := uint32(stack[0])
			codeLen := uint32(stack[1])
			endowmentPtr := uint32(stack[2])
			saltPtr := uint32(stack[3])
			_ = readMemoryBytes(mem, codePtr, codeLen)
			_ = readMemoryBytes(mem, endowmentPtr, 32)
			_ = readMemoryBytes(mem, saltPtr, 32)
			contractPtr := uint32(stack[4])
			revertPtr := uint32(stack[5])
			writeMemoryBytes(mem, contractPtr, event.outs[:20])
			writeMemoryBytes(mem, revertPtr, event.outs[20:])

			content := fmt.Sprintf("contract: %s\nrevert: %s", hexBytes(event.outs[:20]), hexBytes(event.outs[20:]))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "create2", content)
		})
}

func exportCreate1(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "create1",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[2], 32), memArgs(m, stack[0], stack[1]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			codePtr := uint32(stack[0])
			codeLen := uint32(stack[1])
			endowmentPtr := uint32(stack[2])
			_ = readMemoryBytes(mem, codePtr, codeLen)
			_ = readMemoryBytes(mem, endowmentPtr, 32)
			contractPtr := uint32(stack[3])
			revertPtr := uint32(stack[4])
			writeMemoryBytes(mem, contractPtr, event.outs[:20])
			writeMemoryBytes(mem, revertPtr, event.outs[20:])

			content := fmt.Sprintf("contract: %s\nrevert: %s", hexBytes(event.outs[:20]), hexBytes(event.outs[20:]))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "create1", content)
		})
}

func exportAccountBalance(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "account_balance",
		func(m api.Module, stack []uint64) []byte { return memArgs(m, stack[0], 20) },
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			addrPtr := uint32(stack[0])
			addr := readMemoryBytes(mem, addrPtr, 20)
			destPtr := uint32(stack[1])
			writeMemoryBytes(mem, destPtr, event.outs)

			content := fmt.Sprintf("address: %s\nbalance: %s", hexBytes(addr), hexBytes(event.outs))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "account_balance", content)
		})
}

func exportAccountCode(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "account_code",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[0], 20), be32(stack[1]), be32(stack[2]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32},
		[]api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			addrPtr := uint32(stack[0])
			addr := readMemoryBytes(mem, addrPtr, 20)
			destPtr := uint32(stack[3])
			writeMemoryBytes(mem, destPtr, event.outs)
			stack[0] = uint64(len(event.outs))

			content := fmt.Sprintf("address: %s\ncode: %s", hexBytes(addr), hexBytes(event.outs))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "account_code", content)
		})
}

func exportAccountCodeSize(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "account_code_size",
		func(m api.Module, stack []uint64) []byte { return memArgs(m, stack[0], 20) },
		[]api.ValueType{api.ValueTypeI32},
		[]api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			addrPtr := uint32(stack[0])
			addr := readMemoryBytes(mem, addrPtr, 20)
			val := binary.BigEndian.Uint32(event.outs)
			stack[0] = uint64(val)

			content := fmt.Sprintf("address: %s\ncode_size: %d", hexBytes(addr), val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "account_code_size", content)
		})
}

func exportAccountCodehash(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "account_codehash",
		func(m api.Module, stack []uint64) []byte { return memArgs(m, stack[0], 20) },
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			addrPtr := uint32(stack[0])
			addr := readMemoryBytes(mem, addrPtr, 20)
			destPtr := uint32(stack[1])
			writeMemoryBytes(mem, destPtr, event.outs)

			content := fmt.Sprintf("address: %s\ncodehash: %s", hexBytes(addr), hexBytes(event.outs))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "account_codehash", content)
		})
}

func exportReturnDataSize(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "return_data_size",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint32(event.outs)
			stack[0] = uint64(val)

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "return_data_size", content)
		})
}

func exportContractAddress(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "contract_address",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "contract_address", hexBytes(event.outs))
		})
}

func exportMsgReentrant(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "msg_reentrant",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint32(event.outs)
			stack[0] = uint64(val)

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "msg_reentrant", content)
		})
}

func exportMsgSender(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "msg_sender",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "msg_sender", hexBytes(event.outs))
		})
}

func exportMsgValue(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "msg_value",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "msg_value", hexBytes(event.outs))
		})
}

func exportTxInkPrice(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "tx_ink_price",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint32(event.outs)
			stack[0] = uint64(val)

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "tx_ink_price", content)
		})
}

func exportTxGasPrice(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "tx_gas_price",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "tx_gas_price", hexBytes(event.outs))
		})
}

func exportTxOrigin(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "tx_origin",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "tx_origin", hexBytes(event.outs))
		})
}

func exportNativeKeccak256(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "native_keccak256",
		func(m api.Module, stack []uint64) []byte { return memArgs(m, stack[0], stack[1]) },
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			inputPtr := uint32(stack[0])
			inputLen := uint32(stack[1])
			data := readMemoryBytes(mem, inputPtr, inputLen)
			destPtr := uint32(stack[2])
			writeMemoryBytes(mem, destPtr, event.outs)

			content := fmt.Sprintf("input: %s\noutput: %s", hexBytes(data), hexBytes(event.outs))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "native_keccak256", content)
		})
}

func exportStorageCacheBytes32(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "storage_cache_bytes32",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[0], 32), memArgs(m, stack[1], 32))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			keyPtr := uint32(stack[0])
			valuePtr := uint32(stack[1])
			key := readMemoryBytes(mem, keyPtr, 32)
			value := readMemoryBytes(mem, valuePtr, 32)

			_ = event

			content := fmt.Sprintf("key: %s\nvalue:%s", hexBytes(key), hexBytes(value))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "storage_cache_bytes32", content)
		})
}

func exportStorageLoadBytes32(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "storage_load_bytes32",
		func(m api.Module, stack []uint64) []byte { return memArgs(m, stack[0], 32) },
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			keyPtr := uint32(stack[0])
			destPtr := uint32(stack[1])
			key := readMemoryBytes(mem, keyPtr, 32)
			writeMemoryBytes(mem, destPtr, event.outs)

			content := fmt.Sprintf("key: %s\nvalue:%s", hexBytes(key), hexBytes(event.outs))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "storage_load_bytes32", content)
		})
}

func exportStorageFlushCache(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "storage_flush_cache",
		storageFlushCacheArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			_ = event
			// This is NOOP

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "storage_flush_cache", "")
		})
}

func exportEmitLog(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "emit_log",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(be32(stack[2]), memArgs(m, stack[0], stack[1]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			dataPtr := uint32(stack[0])
			len := uint32(stack[1])
			data := readMemoryBytes(mem, dataPtr, len)
			_ = event

			// TODO: convert this to human readable format
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "emit_log", hexBytes(data))
		})
}

func exportCallContract(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "call_contract",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[0], 20), be64(stack[4]), memArgs(m, stack[3], 32), memArgs(m, stack[1], stack[2]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI64, api.ValueTypeI32},
		[]api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			contractPtr := uint32(stack[0])
			dataPtr := uint32(stack[1])
			dataLen := uint32(stack[2])
			valuePtr := uint32(stack[3])
			contract := readMemoryBytes(mem, contractPtr, 20)
			data := readMemoryBytes(mem, dataPtr, dataLen)
			value := readMemoryBytes(mem, valuePtr, 32)
			retPtr := uint32(stack[5])
			writeMemoryBytes(mem, retPtr, event.outs[:4])
			stack[0] = uint64(event.outs[4])

			content := fmt.Sprintf("contract: %s\nvalue: %s\ndata: %s", hexBytes(contract), hexBytes(value), hexBytes(data))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "call_contract", content)
		})
}

func exportDelegateCallContract(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "delegate_call_contract",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[0], 20), be64(stack[3]), memArgs(m, stack[1], stack[2]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI64, api.ValueTypeI32},
		[]api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			contractPtr := uint32(stack[0])
			dataPtr := uint32(stack[1])
			dataLen := uint32(stack[2])
			contract := readMemoryBytes(mem, contractPtr, 20)
			data := readMemoryBytes(mem, dataPtr, dataLen)
			retPtr := uint32(stack[4])
			writeMemoryBytes(mem, retPtr, event.outs[:4])
			stack[0] = uint64(event.outs[4])

			content := fmt.Sprintf("contract: %s\ndata: %s", hexBytes(contract), hexBytes(data))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "delegate_call_contract", content)
		})
}

func exportStaticCallContract(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "static_call_contract",
		func(m api.Module, stack []uint64) []byte {
			return concatArgs(memArgs(m, stack[0], 20), be64(stack[3]), memArgs(m, stack[1], stack[2]))
		},
		[]api.ValueType{api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI32, api.ValueTypeI64, api.ValueTypeI32},
		[]api.ValueType{api.ValueTypeI32},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			contractPtr := uint32(stack[0])
			dataPtr := uint32(stack[1])
			dataLen := uint32(stack[2])
			contract := readMemoryBytes(mem, contractPtr, 20)
			data := readMemoryBytes(mem, dataPtr, dataLen)
			retPtr := uint32(stack[4])
			writeMemoryBytes(mem, retPtr, event.outs[:4])
			stack[0] = uint64(event.outs[4])

			content := fmt.Sprintf("contract: %s\ndata: %s", hexBytes(contract), hexBytes(data))
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "static_call_contract", content)
		})
}

func exportBlockBasefee(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "block_basefee",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "block_basefee", hexBytes(event.outs))
		})
}

func exportChainid(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "chainid",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI64},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint64(event.outs)
			stack[0] = val

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "chainid", content)
		})
}

func exportBlockCoinbase(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "block_coinbase",
		noArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			mem := m.Memory()
			ptr := uint32(stack[0])
			writeMemoryBytes(mem, ptr, event.outs)

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "block_coinbase", hexBytes(event.outs))
		})
}

func exportBlockGasLimit(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "block_gas_limit",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI64},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint64(event.outs)
			stack[0] = val

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "block_gas_limit", content)
		})
}

func exportBlockNumber(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "block_number",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI64},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint64(event.outs)
			stack[0] = val

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "block_number", content)
		})
}

func exportBlockTimestamp(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "block_timestamp",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI64},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint64(event.outs)
			stack[0] = val

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "block_timestamp", content)
		})
}

func exportPayForMemoryGrow(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "pay_for_memory_grow",
		payForMemoryGrowArgs,
		[]api.ValueType{api.ValueTypeI32}, []api.ValueType{},
		func(m api.Module, stack []uint64, event evmEvent) {
			_ = event
			// This is NOOP

			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "pay_for_memory_grow", "")
		})
}

func exportEvmGasLeft(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "evm_gas_left",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI64},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint64(event.outs)
			stack[0] = val

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "evm_gas_left", content)
		})
}

func exportEvmInkLeft(mb wazero.HostModuleBuilder, trace *StylusTrace, record eventSink) wazero.HostModuleBuilder {
	return exportFunc(mb, trace, "evm_ink_left",
		noArgs,
		[]api.ValueType{}, []api.ValueType{api.ValueTypeI64},
		func(m api.Module, stack []uint64, event evmEvent) {
			val := binary.BigEndian.Uint64(event.outs)
			stack[0] = val

			content := fmt.Sprintf("%d", val)
			record.RegisterRecordEvent(tracetypes.EventKindEvmEvent, "evm_ink_left", content)
		})
}

func readMemoryBytes(mem api.Memory, ptr uint32, cnt uint32) []byte {
	res, ok := mem.Read(ptr, cnt)
	if !ok {
		panic("Invalid memory access")
	}

	return res
}

func writeMemoryBytes(mem api.Memory, ptr uint32, bytes []byte) {
	if !mem.Write(ptr, bytes) {
		panic("Invalid memory access")
	}
}

func hexBytes(b []byte) string {
	return fmt.Sprintf("0x%x", b)
}
