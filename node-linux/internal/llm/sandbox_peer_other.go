// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package llm

import (
	"errors"
	"net"
)

func peerPID(net.Conn) (int, int, error) {
	return 0, 0, errors.New("no peer credentials on this system")
}
