package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"mike/backend/extensions"
	"mike/pkg/agent"
	"mike/pkg/logging"
)

// adapterRegistry holds the adapter factories by agent name, filled by `RegisterAdapterFactory()`.
var adapterRegistry = struct {
	sync.RWMutex
	factories map[string]agent.AdapterFactory
}{
	factories: make(map[string]agent.AdapterFactory),
}

// RegisterAdapterFactory replaces the factory for one agent name. A test uses it; production wiring does not.
func RegisterAdapterFactory(name string, fn agent.AdapterFactory) {
	adapterRegistry.Lock()
	defer adapterRegistry.Unlock()
	adapterRegistry.factories[name] = fn
}

// wasmAdapter wraps a wazero WASI reactor module.
//
// Memory model:
//
//	Host → WASM: Alloc(size), write bytes, pass (offset, size) as a `string`
//	  parameter. Alloc → Write → Call → Free.
//	WASM → host: the module calls host-imported store_result(data string), which reads
//	  the string and delivers it on resultCh — synchronous, before fn.Call returns.
//
// mu serializes every call: the module, the allocator and resultCh are not safe for concurrent use.
type wasmAdapter struct {
	mu       sync.Mutex
	runtime  wazero.Runtime
	module   api.Module
	memory   api.Memory
	resultCh chan []byte // receives results from store_result host callback
}

// LoadAdapter returns an extension's adapter: a registered factory's, or the WASM module the manifest names.
func LoadAdapter(ext *extensions.Extension) (agent.AgentAdapter, error) {
	adapterRegistry.RLock()
	factory, ok := adapterRegistry.factories[ext.Name]
	adapterRegistry.RUnlock()
	if ok {
		return factory(), nil
	}

	return loadWasmAdapter(ext)
}

// loadWasmAdapter instantiates the WASI reactor module the manifest names, built with -buildmode=c-shared.
func loadWasmAdapter(ext *extensions.Extension) (agent.AgentAdapter, error) {
	if ext.Manifest.Capabilities.GetAgent() == nil || ext.Manifest.Capabilities.GetAgent().WasmModule == "" {
		return nil, fmt.Errorf("extension %q has no wasm_module configured", ext.Name)
	}

	wasmPath := resolveWasmPath(ext)
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("read wasm module %s: %w", wasmPath, err)
	}

	// wazero names a context per call. Compiling and instantiating are synchronous in-process work with
	// nothing to cancel, so they run detached from the turn that asked for the adapter.
	ctx := context.Background()
	runtime := wazero.NewRuntimeWithConfig(ctx,
		wazero.NewRuntimeConfig().
			WithMemoryLimitPages(512).       // 32 MiB max — ensures safety while providing headroom for persistence spikes
			WithMemoryCapacityFromMax(true), // Size memory to the module's declared max, not just initial
	)

	if _, err := wasi_snapshot_preview1.Instantiate(ctx, runtime); err != nil {
		_ = runtime.Close(ctx)
		return nil, fmt.Errorf("inject wasi: %w", err)
	}

	compiled, err := runtime.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = runtime.Close(ctx)
		return nil, fmt.Errorf("compile wasm module: %w", err)
	}

	resultCh := make(chan []byte, 1)
	_, err = runtime.NewHostModuleBuilder("env").
		NewFunctionBuilder().
		WithFunc(func(ctx context.Context, m api.Module, ptr, length uint32) {
			if length == 0 {
				resultCh <- nil
				return
			}
			data, ok := m.Memory().Read(ptr, length)
			if !ok {
				resultCh <- nil
				return
			}
			result := make([]byte, length)
			copy(result, data)
			resultCh <- result
		}).
		Export("store_result").
		Instantiate(ctx)
	if err != nil {
		_ = runtime.Close(ctx)
		return nil, fmt.Errorf("instantiate env host module: %w", err)
	}

	config := wazero.NewModuleConfig().
		WithStartFunctions("_initialize").
		WithStderr(os.Stderr)

	inst, err := runtime.InstantiateModule(ctx, compiled, config)
	if err != nil {
		_ = runtime.Close(ctx)
		return nil, fmt.Errorf("instantiate wasm module: %w", err)
	}

	mem := inst.Memory()
	if mem == nil {
		_ = runtime.Close(ctx)
		return nil, errors.New("wasm module has no exported memory")
	}

	return &wasmAdapter{
		runtime:  runtime,
		module:   inst,
		memory:   mem,
		resultCh: resultCh,
	}, nil
}

func resolveWasmPath(ext *extensions.Extension) string {
	wasmModule := ext.Manifest.Capabilities.GetAgent().WasmModule

	// Tried in order: the installed folder, the source tree the module build writes into, then the bare
	// module name, which is also what the caller's error names.
	candidates := []string{
		filepath.Join(extensions.InstalledDir(ext), wasmModule),
		filepath.Join(extensions.DefaultExtensionsDir, "agent", ext.Name, wasmModule),
		wasmModule,
	}

	for _, path := range candidates {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}

	return candidates[len(candidates)-1]
}

// allocString allocates WASM linear memory and writes data into it. The module owns the free.
func (a *wasmAdapter) allocString(data []byte) (int32, error) {
	if len(data) == 0 {
		return 0, nil
	}
	allocFn := a.module.ExportedFunction(agent.WasmFnAlloc)
	if allocFn == nil {
		return 0, fmt.Errorf("function %s not exported", agent.WasmFnAlloc)
	}
	results, err := allocFn.Call(context.Background(), api.EncodeI32(int32(len(data))))
	if err != nil {
		return 0, fmt.Errorf("call %s: %w", agent.WasmFnAlloc, err)
	}
	ptr := api.DecodeI32(results[0])
	if ptr == 0 {
		return 0, fmt.Errorf("%s returned 0 (buffer exhausted, size=%d)", agent.WasmFnAlloc, len(data))
	}
	if !a.memory.Write(uint32(ptr), data) {
		return 0, fmt.Errorf("memory write failed at offset %d for %d bytes", ptr, len(data))
	}
	return ptr, nil
}

func (a *wasmAdapter) freeString(ptr int32) {
	freeFn := a.module.ExportedFunction(agent.WasmFnFree)
	if freeFn != nil {
		// A failed free leaks guest bytes until the module is released; the caller has nothing to do
		// with that, and every path that frees is already answering someone else.
		_, _ = freeFn.Call(context.Background(), api.EncodeI32(ptr))
	}
}

// callFnStrings calls an exported WASM function with string parameters. It takes mu.
func (a *wasmAdapter) callFnStrings(ctx context.Context, name string, strs ...string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.callFnStringsLocked(ctx, name, strs...)
}

// callFnStringsLocked is `callFnStrings()` with the lock already held.
func (a *wasmAdapter) callFnStringsLocked(ctx context.Context, name string, strs ...string) ([]byte, error) {
	fn := a.module.ExportedFunction(name)
	if fn == nil {
		return nil, fmt.Errorf("function %q not exported", name)
	}

	var ptrs []int32
	var args []uint64

	for _, s := range strs {
		ptr, err := a.allocString([]byte(s))
		if err != nil {
			for _, p := range ptrs {
				a.freeString(p)
			}
			return nil, err
		}
		ptrs = append(ptrs, ptr)
		args = append(args, api.EncodeI32(ptr), api.EncodeI32(int32(len(s))))
	}

	defer func() {
		for _, p := range ptrs {
			a.freeString(p)
		}
	}()

	if _, err := fn.Call(ctx, args...); err != nil {
		// Drain resultCh; otherwise the next call waits on a result no caller delivers.
		select {
		case <-a.resultCh:
		default:
		}
		return nil, fmt.Errorf("call %s: %w", name, err)
	}

	return a.readResult(ctx)
}

// readResult blocks until the module's store_result callback delivers data, or ctx is done.
func (a *wasmAdapter) readResult(ctx context.Context) ([]byte, error) {
	select {
	case data := <-a.resultCh:
		return data, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("adapter call cancelled while waiting for result: %w", ctx.Err())
	}
}

// Init sends the configuration JSON to the module and reports a failure to start or to validate it.
func (a *wasmAdapter) Init(ctx context.Context, config []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	fn := a.module.ExportedFunction(agent.WasmFnInit)
	if fn == nil {
		return fmt.Errorf("function %s not exported", agent.WasmFnInit)
	}

	ptr, err := a.allocString(config)
	if err != nil {
		return err
	}
	defer a.freeString(ptr)

	result, err := fn.Call(ctx, api.EncodeI32(ptr), api.EncodeI32(int32(len(config))))
	if err != nil {
		return fmt.Errorf("call %s: %w", agent.WasmFnInit, err)
	}
	if api.DecodeI32(result[0]) != 0 {
		return errors.New("adapter init returned error")
	}

	cfgData, err := a.callFnStringsLocked(ctx, agent.WasmFnSubprocessConfig)
	if err != nil {
		return fmt.Errorf("validate SubprocessConfig: %w", err)
	}
	var cfg agent.SubprocessConfig
	// An undecodable answer leaves the zero config, which the refusal below names.
	_ = json.Unmarshal(cfgData, &cfg)
	if cfg.Binary == "" {
		return errors.New("adapter init succeeded but SubprocessConfig returned empty binary (stale WASM?)")
	}

	return nil
}

// SubprocessConfig asks the module how to start the agent's own binary.
func (a *wasmAdapter) SubprocessConfig(ctx context.Context) agent.SubprocessConfig {
	data, err := a.callFnStrings(ctx, agent.WasmFnSubprocessConfig)
	if err != nil || len(data) == 0 {
		logging.For(logging.Agent).Warnf("SubprocessConfig failed: %v", err)
		return agent.SubprocessConfig{}
	}
	var cfg agent.SubprocessConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		logging.For(logging.Agent).Warnf("SubprocessConfig unmarshal failed: %v", err)
		return agent.SubprocessConfig{}
	}
	return cfg
}

// EncodeCommand asks the module to encode one command and its arguments as the agent's stdin bytes.
func (a *wasmAdapter) EncodeCommand(ctx context.Context, cmd string, data []byte) []byte {
	result, err := a.callFnStrings(ctx, agent.WasmFnEncodeCommand, cmd, string(data))
	if err != nil {
		logging.For(logging.Agent).Warnf("EncodeCommand(%q) failed: %v", cmd, err)
		return nil
	}
	return result
}

// ParseOutput asks the module to turn one line of the agent's stdout into events.
func (a *wasmAdapter) ParseOutput(ctx context.Context, data []byte) []agent.Event {
	result, err := a.callFnStrings(ctx, agent.WasmFnParseOutput, string(data))
	if err != nil || len(result) == 0 {
		logging.For(logging.Agent).Warnf("ParseOutput failed: %v", err)
		return nil
	}
	var events []agent.Event
	if err := json.Unmarshal(result, &events); err != nil {
		logging.For(logging.Agent).Warnf("ParseOutput unmarshal failed: %v", err)
		return nil
	}
	return events
}

// HandleUIRequest answers a UI request the module raised, on the channel that carries it.
func (a *wasmAdapter) HandleUIRequest(ctx context.Context, id, method string) []byte {
	result, err := a.callFnStrings(ctx, agent.WasmFnHandleUIRequest, id, method)
	if err != nil {
		logging.For(logging.Agent).Warnf("HandleUIRequest(%q, %q) failed: %v", id, method, err)
		return nil
	}
	return result
}

// Close asks the module to close and releases the wazero runtime. It takes mu.
func (a *wasmAdapter) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()

	fn := a.module.ExportedFunction(agent.WasmFnClose)
	if fn != nil {
		_, _ = fn.Call(context.Background())
	}
	// Teardown keeps no error to report: the adapter is gone either way, and a leaked runtime would
	// still be released with the process.
	if a.module != nil {
		_ = a.module.Close(context.Background())
	}
	if a.runtime != nil {
		_ = a.runtime.Close(context.Background())
	}
}

// ListModels runs the agent binary with --list-models. It does not go through the module.
func (a *wasmAdapter) ListModels(ctx context.Context) []agent.AgentModel {
	cfg := a.SubprocessConfig(ctx)
	if cfg.Binary == "" {
		logging.For(logging.Agent).Infof("ListModels: no binary configured")
		return nil
	}

	cmd := exec.CommandContext(ctx, cfg.Binary, "--list-models")
	cmd.Env = SafeAgentEnv(cfg.Env...)
	output, err := cmd.Output()
	if err != nil {
		logging.For(logging.Agent).Warnf("ListModels: failed to run %s --list-models: %v", cfg.Binary, err)
		return nil
	}

	var models []agent.AgentModel
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "provider") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			fullName := fields[0] + "/" + fields[1]
			var ctxWin *int
			if len(fields) >= 3 {
				if v, err := parseContextWindow(fields[2]); err == nil && v > 0 {
					ctxWin = &v
				}
			}
			models = append(models, agent.AgentModel{Name: fullName, ContextWindow: ctxWin})
		}
	}
	return models
}

// parseContextWindow reads a context window written with a unit, such as 256K or 1M.
func parseContextWindow(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty string")
	}

	var multiplier int64
	lastChar := s[len(s)-1]
	switch lastChar {
	case 'K', 'k':
		multiplier = 1000
		s = s[:len(s)-1]
	case 'M', 'm':
		multiplier = 1000000
		s = s[:len(s)-1]
	case 'G', 'g':
		multiplier = 1000000000
		s = s[:len(s)-1]
	default:
		multiplier = 1
	}

	if multiplier == 1 {
		return strconv.Atoi(s)
	}

	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return int(f * float64(multiplier)), nil
}
