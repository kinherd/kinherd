// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The secrets are bind-mounted with their host owner, and the image runs as the Dockerfile's USER, so the
// documented permissions must let that group read them (a chmod 600 file owned by the host user is unreadable).
func TestQuickstartSecretsReadableByImageUser(t *testing.T) {
	df, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^USER (\d+):(\d+)$`).FindSubmatch(df)
	if m == nil {
		t.Fatal("no USER uid:gid in the Dockerfile")
	}
	gid := string(m[2])
	for _, f := range []string{"../../docker-compose.yml", "../../../docs/HOME-ASSISTANT.md"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if strings.Contains(s, "chmod 600 secrets") {
			t.Errorf("%s: chmod 600 leaves the secrets unreadable for uid %s", f, m[1])
		}
		if !strings.Contains(s, "chgrp "+gid+" secrets/*") || !strings.Contains(s, "chmod 640 secrets/*") {
			t.Errorf("%s: the quickstart must give group %s read access (chgrp %s, chmod 640)", f, gid, gid)
		}
		// with umask 077 the directory is 700: the files are readable, but the group cannot reach them
		if !strings.Contains(s, "chgrp "+gid+" secrets &&") || !strings.Contains(s, "chmod 750 secrets") {
			t.Errorf("%s: the quickstart must let group %s enter the secrets directory (chgrp %s secrets, chmod 750)", f, gid, gid)
		}
		if !strings.Contains(s, "rootless") || !strings.Contains(s, "userns-remap") {
			t.Errorf("%s: no note that rootless Docker/Podman and userns-remap map the gid differently", f)
		}
	}
}
