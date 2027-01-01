// SPDX-License-Identifier: Apache-2.0

package server

import (
	"strings"
	"testing"

	"kinherd.dev/hub/server/internal/recipe"
	"kinherd.dev/hub/server/internal/store"
)

// A new recipe whose model version is written as a fraction is refused; one that was stored before stays in use.
func TestRecipeVersionAsFraction(t *testing.T) {
	priv, trust := publisher(t)
	e := newEnv(t, trust)
	doc := func(id string) []byte {
		return signedRecipe(t, priv, `schema: 1
id: `+id+`
version: 1
title: A test recipe
match: {model: Smart TV Pro}
node: {adapter: android}
models: [{id: efficientnet-lite4-int8, version: 1.10}]
author: test
`)
	}
	old := doc("old-recipe")
	r, err := recipe.Parse(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddRecipe(store.StoredRecipe{ID: r.ID, Version: r.Version, Title: r.Title, Doc: string(r.Canonical()), KeyID: r.KeyID(), Source: "upload"}, false); err != nil {
		t.Fatal(err)
	}
	if res := e.do("POST", "/v1/admin/recipes", adminKey, doc("new-recipe")); res.status != 400 || !strings.Contains(string(res.body), "in quotes") {
		t.Errorf("version 1.10: %d %s", res.status, res.body)
	}
	if res := e.do("GET", "/public/v1/registry/recipes", "", nil); !strings.Contains(string(res.body), r.ID) {
		t.Errorf("the stored recipe is gone: %s", res.body)
	}
}
