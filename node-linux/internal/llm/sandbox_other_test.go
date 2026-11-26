// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package llm

import "errors"

func probeSyscall(string) error { return errors.New("not tried") }
