// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"

	"go.yaml.in/yaml/v3"

	"kinherd.dev/hub/server/internal/signing"
)

// SignDocument signs a recipe or manifest file (YAML or JSON) with priv and returns the file with its "signature"
// field set (replacing any previous one). YAML keeps its layout and comments; JSON is re-indented with two spaces.
// The result is verified before it is returned.
func SignDocument(b []byte, priv ed25519.PrivateKey) ([]byte, signing.Signature, error) {
	doc, err := DecodeDoc(b)
	if err != nil {
		return nil, signing.Signature{}, err
	}
	sig, err := signing.Sign(doc, priv)
	if err != nil {
		return nil, signing.Signature{}, err
	}
	var out []byte
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '{' {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doc); err != nil {
			return nil, sig, err
		}
		out = buf.Bytes()
	} else if out, err = setYAMLSignature(b, sig); err != nil {
		return nil, sig, err
	}
	check, err := DecodeDoc(out)
	if err != nil {
		return nil, sig, fmt.Errorf("re-reading the signed file: %w", err)
	}
	if _, err := signing.NewKeyring(priv.Public().(ed25519.PublicKey)).Verify(check); err != nil {
		return nil, sig, fmt.Errorf("the signed file does not verify (YAML round trip changed it?): %w", err)
	}
	return out, sig, nil
}

func setYAMLSignature(b []byte, sig signing.Signature) ([]byte, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("YAML: the document must be a mapping")
	}
	m := root.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == signing.SignatureField {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			break
		}
	}
	str := func(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }
	m.Content = append(m.Content, str(signing.SignatureField), &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map",
		Content: []*yaml.Node{str("keyId"), str(sig.KeyID), str("sig"), str(sig.Sig)}})
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

// VerifyDocument checks a YAML or JSON file's signature against keys and returns the signer's keyId.
func VerifyDocument(b []byte, keys *signing.Keyring) (string, error) {
	doc, err := DecodeDoc(b)
	if err != nil {
		return "", err
	}
	return keys.Verify(doc)
}
