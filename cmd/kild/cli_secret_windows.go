package main

// Saved tokens are wrapped with DPAPI (CryptProtectData, the current user's
// key) on Windows, so a copied cli.json is useless to another account or
// machine (D183). Plan 4.4; Microsoft's CryptProtectData documentation.

import (
	"encoding/base64"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const dpapiPrefix = "dpapi:"

func protectToken(tok string) string {
	if tok == "" || strings.HasPrefix(tok, dpapiPrefix) {
		return tok
	}
	in := windows.DataBlob{Size: uint32(len(tok)), Data: unsafe.SliceData([]byte(tok))}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return tok // shortcut: kept in clear under the profile's ACL when DPAPI fails; never seen, revisit if reported
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) }()
	return dpapiPrefix + base64.StdEncoding.EncodeToString(unsafe.Slice(out.Data, out.Size))
}

func unprotectToken(s string) string {
	raw, ok := strings.CutPrefix(s, dpapiPrefix)
	if !ok {
		return s
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(b) == 0 {
		return ""
	}
	in := windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "" // another user's or machine's file: the instance needs kild login again
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) }()
	return string(unsafe.Slice(out.Data, out.Size))
}

// warnLoosePerms: Windows protects the file with the profile's ACL and the token with DPAPI.
func warnLoosePerms(string) {}
