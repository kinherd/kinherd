// SPDX-License-Identifier: Apache-2.0

package runtime

import goruntime "runtime"

func numCPU() int { return goruntime.NumCPU() }
