// SPDX-License-Identifier: Apache-2.0

//go:build !linux || nolitert

package runtime

import "errors"

// Without Linux (or with -tags nolitert, a fully static probe-only binary) there is no inference runtime.

// LibraryCandidates are the library names the Linux build looks for.
var LibraryCandidates = []string{"libtensorflowlite_c.so", "libtensorflow-lite.so.2.14.1"}

type interp struct{}

func Load(string) (*struct{}, error) { return nil, ErrNoRuntime }

// Info reports that there is no runtime.
func Info() (RuntimeInfo, error) { return RuntimeInfo{}, ErrNoRuntime }

func openInterp(string, int) (*interp, error) { return nil, ErrNoRuntime }
func (p *interp) backend() string             { return "" }
func (p *interp) inputs() []TensorInfo        { return nil }
func (p *interp) outputs() []TensorInfo       { return nil }
func (p *interp) invoke([]byte) ([]byte, error) {
	return nil, errors.New("no runtime")
}
func (p *interp) close() {}
