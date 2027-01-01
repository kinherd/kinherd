// SPDX-License-Identifier: Apache-2.0

package packages

import "kinherd.dev/hub/server/internal/signing"

// Check is what Commit asks of a manifest, for a publisher who wants to know before the upload.
func Check(keys *signing.Keyring, manifest []byte) error {
	if _, _, err := Verify(keys, manifest); err != nil {
		return err
	}
	return checkNew(manifest)
}
