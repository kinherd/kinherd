// SPDX-License-Identifier: Apache-2.0

//go:build linux && !nolitert

package runtime

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The TensorFlow Lite C API (tensorflow/lite/core/c/c_api.h) is loaded at run time with dlopen (purego), so the
// node is one Go binary that cross-compiles without cgo and still runs where no runtime is installed (probe
// only). Interpreters created through this API apply the XNNPACK delegate by default when the library was built
// with it (the default for x86_64 and arm64 CMake/Bazel builds and Debian's libtensorflow-lite).

// LibraryCandidates are tried in order when no explicit path is configured.
var LibraryCandidates = []string{
	"libtensorflowlite_c.so",       // upstream C API build (CMake tensorflow/lite/c, Bazel //tensorflow/lite/c:tensorflowlite_c)
	"libtensorflowlite_c.so.2",     //
	"libtensorflow-lite.so.2.14.1", // Debian/Ubuntu libtensorflow-lite2.14.1 (exports the C API)
	"libtensorflow-lite.so",        //
}

type api struct {
	handle uintptr
	path   string

	version              func() string
	modelCreateFromFile  func(path string) uintptr
	modelDelete          func(m uintptr)
	optionsCreate        func() uintptr
	optionsSetNumThreads func(o uintptr, n int32)
	optionsDelete        func(o uintptr)
	interpCreate         func(m, o uintptr) uintptr
	interpDelete         func(i uintptr)
	allocate             func(i uintptr) int32
	inputCount           func(i uintptr) int32
	inputTensor          func(i uintptr, idx int32) uintptr
	outputCount          func(i uintptr) int32
	outputTensor         func(i uintptr, idx int32) uintptr
	invoke               func(i uintptr) int32
	tensorType           func(t uintptr) int32
	tensorNumDims        func(t uintptr) int32
	tensorDim            func(t uintptr, i int32) int32
	tensorByteSize       func(t uintptr) uintptr
	tensorData           func(t uintptr) unsafe.Pointer
	tensorQuant          func(t uintptr) uint64 // struct {float scale; int32 zero_point} in one register
	xnnpack              bool
}

var (
	loadOnce sync.Once
	loaded   *api
	loadErr  error
)

// searchDirs are the library directories searched besides the dynamic loader's own path.
func searchDirs() []string {
	dirs := []string{}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe), filepath.Join(filepath.Dir(exe), "lib"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "lib"), filepath.Join(home, ".local", "lib", "aigw-node"))
	}
	return dirs
}

// Load opens the TFLite C library: explicit (a path, or AIGW_TFLITE_LIB), else the candidates beside the
// binary, in ~/.local/lib, then on the loader's path. Later calls return the first result.
func Load(explicit string) (*api, error) {
	loadOnce.Do(func() {
		var tries []string
		if explicit == "" {
			explicit = os.Getenv("AIGW_TFLITE_LIB")
		}
		if explicit != "" {
			tries = []string{explicit}
		} else {
			for _, d := range searchDirs() {
				for _, c := range LibraryCandidates {
					tries = append(tries, filepath.Join(d, c))
				}
			}
			tries = append(tries, LibraryCandidates...)
		}
		var errs []string
		for _, p := range tries {
			if strings.Contains(p, "/") {
				if _, err := os.Stat(p); err != nil {
					continue
				}
			}
			h, err := purego.Dlopen(p, purego.RTLD_NOW|purego.RTLD_LOCAL)
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			a, err := bind(h, p)
			if err != nil {
				errs = append(errs, p+": "+err.Error())
				continue
			}
			loaded = a
			return
		}
		if len(errs) == 0 {
			errs = []string{"none of " + strings.Join(LibraryCandidates, ", ") + " found"}
		}
		loadErr = fmt.Errorf("%w: %s", ErrNoRuntime, strings.Join(errs, "; "))
	})
	return loaded, loadErr
}

func bind(h uintptr, path string) (a *api, err error) {
	defer func() {
		if r := recover(); r != nil { // RegisterLibFunc panics on a missing symbol
			err = fmt.Errorf("not a TFLite C API library: %v", r)
		}
	}()
	a = &api{handle: h, path: path}
	reg := func(fn any, name string) { purego.RegisterLibFunc(fn, h, name) }
	reg(&a.version, "TfLiteVersion")
	reg(&a.modelCreateFromFile, "TfLiteModelCreateFromFile")
	reg(&a.modelDelete, "TfLiteModelDelete")
	reg(&a.optionsCreate, "TfLiteInterpreterOptionsCreate")
	reg(&a.optionsSetNumThreads, "TfLiteInterpreterOptionsSetNumThreads")
	reg(&a.optionsDelete, "TfLiteInterpreterOptionsDelete")
	reg(&a.interpCreate, "TfLiteInterpreterCreate")
	reg(&a.interpDelete, "TfLiteInterpreterDelete")
	reg(&a.allocate, "TfLiteInterpreterAllocateTensors")
	reg(&a.inputCount, "TfLiteInterpreterGetInputTensorCount")
	reg(&a.inputTensor, "TfLiteInterpreterGetInputTensor")
	reg(&a.outputCount, "TfLiteInterpreterGetOutputTensorCount")
	reg(&a.outputTensor, "TfLiteInterpreterGetOutputTensor")
	reg(&a.invoke, "TfLiteInterpreterInvoke")
	reg(&a.tensorType, "TfLiteTensorType")
	reg(&a.tensorNumDims, "TfLiteTensorNumDims")
	reg(&a.tensorDim, "TfLiteTensorDim")
	reg(&a.tensorByteSize, "TfLiteTensorByteSize")
	reg(&a.tensorData, "TfLiteTensorData")
	reg(&a.tensorQuant, "TfLiteTensorQuantizationParams")
	// XNNPACK compiled in: the upstream C API exports its delegate; Debian's build exports the default-delegate hook.
	for _, s := range []string{"TfLiteXNNPackDelegateCreate", "_ZN6tflite26MaybeCreateXNNPACKDelegateEP13TfLiteContextNS_17XNNPackQS8OptionsE",
		"_ZN6tflite22AcquireXNNPACKDelegateEv"} {
		if _, err := purego.Dlsym(h, s); err == nil {
			a.xnnpack = true
			break
		}
	}
	return a, nil
}

// Info describes the loaded runtime.
func Info() (RuntimeInfo, error) {
	a, err := Load("")
	if err != nil {
		return RuntimeInfo{}, err
	}
	return RuntimeInfo{Library: filepath.Base(a.path), Version: a.version(), XNNPACK: a.xnnpack}, nil
}

// interp is one loaded model.
type interp struct {
	a      *api
	model  uintptr
	opts   uintptr
	it     uintptr
	mu     sync.Mutex
	closed bool
}

func openInterp(path string, threads int) (*interp, error) {
	a, err := Load("")
	if err != nil {
		return nil, err
	}
	m := a.modelCreateFromFile(path)
	if m == 0 {
		return nil, errors.New("TfLiteModelCreateFromFile failed (not a valid .tflite file?)")
	}
	o := a.optionsCreate()
	a.optionsSetNumThreads(o, int32(max(1, threads)))
	it := a.interpCreate(m, o)
	if it == 0 {
		a.optionsDelete(o)
		a.modelDelete(m)
		return nil, errors.New("TfLiteInterpreterCreate failed (unsupported ops?)")
	}
	if st := a.allocate(it); st != 0 {
		a.interpDelete(it)
		a.optionsDelete(o)
		a.modelDelete(m)
		return nil, fmt.Errorf("TfLiteInterpreterAllocateTensors failed (status %d)", st)
	}
	return &interp{a: a, model: m, opts: o, it: it}, nil
}

func (p *interp) backend() string {
	if p.a.xnnpack {
		return "xnnpack-cpu"
	}
	return "tflite-cpu"
}

func (p *interp) tensorInfo(t uintptr) TensorInfo {
	n := int(p.a.tensorNumDims(t))
	ti := TensorInfo{Type: TensorType(p.a.tensorType(t)), Bytes: int(p.a.tensorByteSize(t))}
	for i := 0; i < n; i++ {
		ti.Shape = append(ti.Shape, int(p.a.tensorDim(t, int32(i))))
	}
	q := p.a.tensorQuant(t)
	ti.Scale = math.Float32frombits(uint32(q))
	ti.ZeroPoint = int32(uint32(q >> 32))
	return ti
}

func (p *interp) inputs() []TensorInfo {
	var out []TensorInfo
	for i := int32(0); i < p.a.inputCount(p.it); i++ {
		out = append(out, p.tensorInfo(p.a.inputTensor(p.it, i)))
	}
	return out
}

func (p *interp) outputs() []TensorInfo {
	var out []TensorInfo
	for i := int32(0); i < p.a.outputCount(p.it); i++ {
		out = append(out, p.tensorInfo(p.a.outputTensor(p.it, i)))
	}
	return out
}

// invoke copies in into input 0, runs, and copies output 0 into a new slice. Serialised per interpreter.
func (p *interp) invoke(in []byte) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("model unloaded")
	}
	t := p.a.inputTensor(p.it, 0)
	if n := int(p.a.tensorByteSize(t)); n != len(in) {
		return nil, fmt.Errorf("input is %d bytes, the model wants %d", len(in), n)
	}
	if len(in) > 0 {
		dst := unsafe.Slice((*byte)(p.a.tensorData(t)), len(in))
		copy(dst, in)
	}
	if st := p.a.invoke(p.it); st != 0 {
		return nil, fmt.Errorf("TfLiteInterpreterInvoke failed (status %d)", st)
	}
	o := p.a.outputTensor(p.it, 0)
	n := int(p.a.tensorByteSize(o))
	out := make([]byte, n)
	if n > 0 {
		copy(out, unsafe.Slice((*byte)(p.a.tensorData(o)), n))
	}
	return out, nil
}

func (p *interp) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	p.a.interpDelete(p.it)
	p.a.optionsDelete(p.opts)
	p.a.modelDelete(p.model)
}
