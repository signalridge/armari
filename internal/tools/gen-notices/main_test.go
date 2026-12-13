package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStripJSONCommentsAndTrailingCommas(t *testing.T) {
	src := `{
  // line comment
  "a": [1, 2,], /* block */
  "b": "keep, ] in string",
}`
	got := string(stripJSONCommentsAndTrailingCommas([]byte(src)))
	if strings.Contains(got, "line comment") || strings.Contains(got, "block") {
		t.Fatalf("comments were not stripped: %s", got)
	}
	if !strings.Contains(got, `"keep, ] in string"`) {
		t.Fatalf("string content corrupted: %s", got)
	}
	if strings.Contains(got, "2,]") || strings.Contains(got, ",\n}") {
		t.Fatalf("trailing commas remained: %s", got)
	}
}

func TestClassifyLicenseAndAllowlistGate(t *testing.T) {
	classifyCases := []struct {
		name string
		text string
		want string
	}{
		{
			name: "MPL-2.0",
			text: "Mozilla Public License Version 2.0\nIncompatible With Secondary Licenses means GNU General Public License or GNU Affero General Public License.",
			want: "MPL-2.0",
		},
		{
			name: "LGPL-3.0-only",
			text: "GNU LESSER GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\nThis version of the GNU Lesser General Public License incorporates the terms and conditions of version 3 of the GNU General Public License.",
			want: "LGPL-3.0-only",
		},
		{
			name: "LGPL-2.1-or-later",
			text: "GNU LESSER GENERAL PUBLIC LICENSE\nVersion 2.1, February 1999\neither version 2.1 of the License, or (at your option) any later version.",
			want: "LGPL-2.1-or-later",
		},
		{
			name: "LGPL-2.1-only",
			text: "GNU LESSER GENERAL PUBLIC LICENSE\nVersion 2.1, February 1999\n",
			want: "LGPL-2.1-only",
		},
		{
			name: "AGPL-3.0-or-later",
			text: "GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3, 19 November 2007\neither version 3 of the License, or (at your option) any later version.",
			want: "AGPL-3.0-or-later",
		},
		{
			name: "AGPL-1.0",
			text: "Affero General Public License, Version 1, March 2002",
			want: "AGPL-1.0",
		},
		{
			name: "GPL-3.0-only",
			text: "GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\n",
			want: "GPL-3.0-only",
		},
		{
			name: "GPL-2.0-or-later",
			text: "GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991\neither version 2 of the License, or (at your option) any later version.",
			want: "GPL-2.0-or-later",
		},
		{
			name: "GPL-2.0-only",
			text: "GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991\n",
			want: "GPL-2.0-only",
		},
		{
			name: "CPAL-1.0",
			text: "Common Public Attribution License Version 1.0 (CPAL)",
			want: "CPAL-1.0",
		},
		{
			name: "SSPL-1.0",
			text: "Server Side Public License (SSPL) Version 1",
			want: "SSPL-1.0",
		},
	}
	for _, tc := range classifyCases {
		t.Run("classify/"+tc.name, func(t *testing.T) {
			if got := classifyLicenseText(tc.text); got != tc.want {
				t.Fatalf("classifyLicenseText(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}

	gateCases := []struct {
		name    string
		pkg     string
		license string
		files   []licenseFile
		wantOK  bool
	}{
		{name: "MIT", pkg: "ok-pkg", license: "MIT", wantOK: true},
		{name: "BSD-2-Clause", pkg: "ok-pkg", license: "BSD-2-Clause", wantOK: true},
		{name: "BSD-3-Clause", pkg: "ok-pkg", license: "BSD-3-Clause", wantOK: true},
		{name: "Apache-2.0", pkg: "ok-pkg", license: "Apache-2.0", wantOK: true},
		{name: "ISC", pkg: "ok-pkg", license: "ISC", wantOK: true},
		{name: "MPL-2.0", pkg: "ok-pkg", license: "MPL-2.0", wantOK: true},
		{name: "Zlib", pkg: "ok-pkg", license: "Zlib", wantOK: true},
		{name: "0BSD", pkg: "ok-pkg", license: "0BSD", wantOK: true},
		{name: "Unicode-3.0", pkg: "ok-pkg", license: "Unicode-3.0", wantOK: true},
		{name: "CC0-1.0", pkg: "ok-pkg", license: "CC0-1.0", wantOK: true},
		{name: "BlueOak-1.0.0", pkg: "ok-pkg", license: "BlueOak-1.0.0", wantOK: true},
		{name: "Unlicense", pkg: "ok-pkg", license: "Unlicense", wantOK: true},
		{name: "PSF-2.0", pkg: "ok-pkg", license: "PSF-2.0", wantOK: true},
		{name: "MIT-or-Apache", pkg: "ok-pkg", license: "(MIT OR Apache-2.0)", wantOK: true},
		{name: "MIT-slash-Apache", pkg: "ok-pkg", license: "MIT / Apache-2.0", wantOK: true},
		{name: "GPL-3.0", pkg: "ok-pkg", license: "GPL-3.0", wantOK: true},
		{name: "GPL-3.0-or-later", pkg: "ok-pkg", license: "GPL-3.0-or-later", wantOK: true},
		{name: "GPL-3.0-only", pkg: "ok-pkg", license: "GPL-3.0-only", wantOK: true},
		{name: "AGPL-3.0", pkg: "ok-pkg", license: "AGPL-3.0", wantOK: true},
		{name: "AGPL-3.0-or-later", pkg: "ok-pkg", license: "AGPL-3.0-or-later", wantOK: true},
		{name: "AGPL-3.0-only", pkg: "ok-pkg", license: "AGPL-3.0-only", wantOK: true},
		{name: "LGPL-3.0", pkg: "ok-pkg", license: "LGPL-3.0", wantOK: true},
		{name: "LGPL-3.0-only", pkg: "ok-pkg", license: "LGPL-3.0-only", wantOK: true},
		{name: "LGPL-3.0-or-later", pkg: "ok-pkg", license: "LGPL-3.0-or-later", wantOK: true},
		{name: "LGPL-2.1-or-later", pkg: "ok-pkg", license: "LGPL-2.1-or-later", wantOK: true},
		{name: "GPL-2.0-or-later", pkg: "ok-pkg", license: "GPL-2.0-or-later", wantOK: true},
		{name: "MIT-or-GPL-3.0", pkg: "ok-pkg", license: "MIT OR GPL-3.0", wantOK: true},
		{name: "CC-BY-4.0-data", pkg: "csl-styles-data", license: "CC-BY-4.0", wantOK: true},
		{name: "CC-BY-4.0-code", pkg: "some-code-lib", license: "CC-BY-4.0", wantOK: false},
		{name: "GPL-2.0-only", pkg: "bad-pkg", license: "GPL-2.0-only", wantOK: false},
		{name: "GPL-2.0-bare", pkg: "bad-pkg", license: "GPL-2.0", wantOK: false},
		{name: "LGPL-2.1-only", pkg: "bad-pkg", license: "LGPL-2.1-only", wantOK: false},
		{name: "AGPL-1.0", pkg: "bad-pkg", license: "AGPL-1.0", wantOK: false},
		{name: "CPAL-1.0", pkg: "bad-pkg", license: "CPAL-1.0", wantOK: false},
		{name: "MIT-and-CPAL-1.0", pkg: "bad-pkg", license: "MIT AND CPAL-1.0", wantOK: false},
		{name: "CPAL-and-parens-MIT-or-Apache", pkg: "bad-pkg", license: "CPAL-1.0 AND (MIT OR Apache-2.0)", wantOK: false},
		{name: "Parens-MIT-or-Apache-and-CPAL", pkg: "bad-pkg", license: "(MIT OR Apache-2.0) AND CPAL-1.0", wantOK: false},
		{name: "Parens-MIT-or-CPAL-and-GPL2", pkg: "bad-pkg", license: "(MIT OR CPAL-1.0) AND GPL-2.0-only", wantOK: false},
		{name: "Parens-MIT-or-CPAL-and-Apache", pkg: "ok-pkg", license: "(MIT OR CPAL-1.0) AND Apache-2.0", wantOK: true},
		{name: "MIT-or-parens-CPAL-and-Apache", pkg: "ok-pkg", license: "MIT OR (CPAL-1.0 AND Apache-2.0)", wantOK: true},
		{name: "Unbalanced-parens", pkg: "bad-pkg", license: "(MIT OR Apache-2.0", wantOK: false},
		{name: "SSPL-1.0", pkg: "bad-pkg", license: "SSPL-1.0", wantOK: false},
		{name: "Commons-Clause", pkg: "bad-pkg", license: "Apache-2.0 WITH Commons-Clause", wantOK: false},
		{name: "CC-BY-NC-4.0", pkg: "bad-pkg", license: "CC-BY-NC-4.0", wantOK: false},
		{name: "CC-BY-ND-4.0", pkg: "bad-pkg", license: "CC-BY-ND-4.0", wantOK: false},
		{name: "UNLICENSED", pkg: "bad-pkg", license: "UNLICENSED", wantOK: false},
		{name: "SEE-LICENSE-IN", pkg: "bad-pkg", license: "SEE LICENSE IN LICENSE.txt", wantOK: false},
		{name: "CC-BY-SA-3.0", pkg: "bad-pkg", license: "CC-BY-SA-3.0", wantOK: false},
		{name: "UNKNOWN", pkg: "bad-pkg", license: "UNKNOWN", wantOK: false},
		{name: "Empty", pkg: "bad-pkg", license: "", wantOK: false},
		{
			name:    "Undeclared-GPL-2.0-only-file",
			pkg:     "bad-pkg",
			license: "MIT",
			files:   []licenseFile{{Name: "LICENSE", Text: "GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991\n"}},
			wantOK:  false,
		},
		{
			name:    "Undeclared-GPL-3.0-file",
			pkg:     "ok-pkg",
			license: "GPL-3.0-only",
			files:   []licenseFile{{Name: "LICENSE", Text: "GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\n"}},
			wantOK:  true,
		},
		{
			name:    "Proprietary-file",
			pkg:     "bad-pkg",
			license: "MIT",
			files:   []licenseFile{{Name: "LICENSE", Text: "All rights reserved. Proprietary commercial license."}},
			wantOK:  false,
		},
	}
	for _, tc := range gateCases {
		t.Run("gate/"+tc.name, func(t *testing.T) {
			err := enforceLicenseGate([]depRecord{{
				Ecosystem: "npm",
				Name:      tc.pkg,
				Version:   "1.0.0",
				License:   tc.license,
				Files:     tc.files,
			}})
			if tc.wantOK && err != nil {
				t.Fatalf("expected license %q to pass gate, got: %v", tc.license, err)
			}
			if !tc.wantOK {
				if err == nil {
					t.Fatalf("expected gate to reject %q", tc.license)
				}
				if !strings.Contains(err.Error(), tc.pkg+"@1.0.0") {
					t.Fatalf("expected package name in error for %q, got: %v", tc.license, err)
				}
			}
		})
	}

	dualGo := detectGoLicense([]licenseFile{
		{Name: "LICENSE-APACHE", Text: "Apache License\nVersion 2.0, January 2004"},
		{Name: "LICENSE-MIT", Text: "MIT License\nPermission is hereby granted, free of charge, without restriction."},
		{Name: "NOTICE", Text: "Third-Party Notice"},
	})
	if dualGo != "MIT OR Apache-2.0" {
		t.Fatalf("dual Go license detected as %q, want %q", dualGo, "MIT OR Apache-2.0")
	}
}

func TestBunLockNestedKeysAndLegacyObjectLicense(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "package.json"), []byte(`{
  "name": "test-app",
  "dependencies": {"parent": "1.0.0"}
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "bun.lock"), []byte(`{
  "lockfileVersion": 2,
  "packages": {
    "parent": ["parent@1.0.0", "", {}, "sha512-x"],
    "parent/child": ["child@2.0.0", "", {}, "sha512-y"],
    "@scope/a/@scope/b": ["@scope/b@3.0.0", "", {}, "sha512-z"],
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	writePkg := func(rel, pkgJSON, lic string) {
		dir := filepath.Join(tmp, "node_modules", rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "LICENSE"), []byte(lic), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mit := "MIT License\n\nPermission is hereby granted, free of charge, to any person obtaining a copy without restriction."
	// Legacy object license {"type":"MIT"} on parent, hoisted wrong version of child at top-level,
	// and real nested child inside parent/node_modules/child.
	writePkg("parent", `{"name":"parent","version":"1.0.0","license":{"type":"MIT"}}`, mit)
	writePkg("child", `{"name":"child","version":"0.9.0","license":"UNLICENSED"}`, "Proprietary")
	writePkg(filepath.Join("parent", "node_modules", "child"), `{"name":"child","version":"2.0.0","license":"MIT"}`, mit)
	writePkg(filepath.Join("@scope", "a", "node_modules", "@scope", "b"), `{"name":"@scope/b","version":"3.0.0","licenses":[{"type":"ISC"}]}`, "Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee, provided that the above copyright notice appears.")

	cross, _, gated, err := collectNpmDeps(tmp)
	if err != nil {
		t.Fatalf("collectNpmDeps failed on nested bun.lock keys / object license: %v", err)
	}
	if len(cross) != 3 {
		t.Fatalf("expected 3 cross-platform packages, got %d: %+v", len(cross), cross)
	}
	if err := enforceLicenseGate(gated); err != nil {
		t.Fatalf("nested + object license records should pass allowlist gate: %v", err)
	}
}

func TestBunLockOnlyGateIgnoresStrayNodeModulesAndPrefersDeclaredSPDX(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "package.json"), []byte(`{
  "name": "test-app",
  "dependencies": {"typescript": "6.0.3"}
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "bun.lock"), []byte(`{
  "lockfileVersion": 2,
  "packages": {
    "typescript": ["typescript@6.0.3", "", {}, "sha512-ts"],
    "@esbuild/darwin-arm64": ["@esbuild/darwin-arm64@0.25.0", "", {"os": "darwin", "cpu": "arm64"}, "sha512-eb"],
    "@esbuild/linux-x64": ["@esbuild/linux-x64@0.25.0", "", {"os": "linux", "cpu": "x64"}, "sha512-eb-lin"]
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	writePkg := func(rel, pkgJSON string, files map[string]string) {
		dir := filepath.Join(tmp, "node_modules", rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		for name, text := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Locked package with declared Apache-2.0 SPDX license and Microsoft-style boilerplate
	// mentioning GNU Lesser General Public License should classify by declared SPDX first.
	writePkg("typescript", `{"name":"typescript","version":"6.0.3","license":"Apache-2.0"}`, map[string]string{
		"LICENSE.txt":              "Apache License, Version 2.0",
		"ThirdPartyNoticeText.txt": "Microsoft Third-Party Notice\nMay reference GNU Lesser General Public License components in optional notices.",
		"NOTICE.txt":               "Boilerplate notice mentioning GNU Lesser General Public License.",
	})
	// Platform-optional package present in bun.lock AND installed on disk should be gated.
	writePkg(filepath.Join("@esbuild", "darwin-arm64"), `{"name":"@esbuild/darwin-arm64","version":"0.25.0","license":"MIT"}`, map[string]string{
		"LICENSE.md": "MIT License\nPermission is hereby granted, free of charge, without restriction.",
	})
	// Stray un-locked package left in node_modules by a bunx call (NOT in bun.lock).
	writePkg(filepath.Join("@typescript", "typescript-darwin-arm64"), `{"name":"@typescript/typescript-darwin-arm64","version":"7.0.0-dev","license":"UNLICENSED"}`, map[string]string{
		"ThirdPartyNoticeText.txt": "Microsoft boilerplate referencing GNU Lesser General Public License",
	})

	cross, platform, gated, err := collectNpmDeps(tmp)
	if err != nil {
		t.Fatalf("collectNpmDeps: %v", err)
	}
	if len(cross) != 1 || len(platform) != 2 || len(gated) != 2 {
		t.Fatalf("unexpected counts cross=%d platform=%d gated=%d (stray package must not be enumerated)", len(cross), len(platform), len(gated))
	}
	for _, rec := range gated {
		if strings.Contains(rec.Name, "typescript-darwin-arm64") {
			t.Fatalf("stray node_modules package leaked into lockfile gate: %+v", rec)
		}
	}
	if err := enforceLicenseGate(gated); err != nil {
		t.Fatalf("expected locked Apache-2.0 + MIT packages to pass even with stray package and boilerplate NOTICE: %v", err)
	}

	// When no SPDX license is declared in package.json, fall back to text heuristics.
	writePkg("undeclared-bad", `{"name":"undeclared-bad","version":"1.0.0"}`, map[string]string{
		"LICENSE": "GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991\n",
	})
	undeclaredRec, err := loadNpmPackageRecord(filepath.Join(tmp, "node_modules", "undeclared-bad"), "undeclared-bad", "1.0.0", "transitive")
	if err != nil {
		t.Fatalf("loadNpmPackageRecord(undeclared-bad): %v", err)
	}
	if undeclaredRec.LicenseDeclared {
		t.Fatalf("expected LicenseDeclared=false when package.json omits license")
	}
	if err := enforceLicenseGate([]depRecord{undeclaredRec}); err == nil {
		t.Fatal("expected undeclared package with GPL-2.0-only LICENSE text to fail fallback heuristic gate")
	}
}

func TestNoticesRepoCheckAndDriftDetection(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	if err := run(repoRoot, "THIRD_PARTY_NOTICES.md", true, false); err != nil {
		t.Fatalf("repo notices check failed: %v", err)
	}

	tmpOut := filepath.Join(t.TempDir(), "THIRD_PARTY_NOTICES.md")
	if err := os.WriteFile(tmpOut, []byte("# stale notices\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(repoRoot, tmpOut, true, false); err == nil {
		t.Fatal("expected -check to fail on stale THIRD_PARTY_NOTICES.md")
	}
	if err := runWithOptions(repoRoot, tmpOut, true, false, true); err == nil {
		t.Fatal("expected -check -report-only to still fail on stale THIRD_PARTY_NOTICES.md")
	}
	if err := runWithOptions(repoRoot, "THIRD_PARTY_NOTICES.md", true, false, true); err != nil {
		t.Fatalf("repo notices check with -report-only failed: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(repoRoot, "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatalf("read THIRD_PARTY_NOTICES.md: %v", err)
	}
	notices := string(raw)
	for _, want := range []string{
		"The FreeType Project LICENSE",
		"www.freetype.org",
		"Independent JPEG Group",
		"D. R. Commander",
		"OpenJPEG",
		"Universite catholique de Louvain",
		"Little CMS",
		"Marti Maria Saguer",
		"Jean-loup Gailly",
		"libpng",
		"Anti-Grain Geometry",
	} {
		if !strings.Contains(notices, want) {
			t.Fatalf("THIRD_PARTY_NOTICES.md missing PDFium sub-library notice %q", want)
		}
	}
}

func TestReportOnlyModeAllowsIncompatibleLicensesWithoutFailing(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module example.com/test\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "package.json"), []byte(`{"name":"test-app","dependencies":{"bad":"1.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "bun.lock"), []byte(`{"lockfileVersion":2,"packages":{"bad":["bad@1.0.0","",{}, "sha512-x"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(tmp, "node_modules", "bad")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "package.json"), []byte(`{"name":"bad","version":"1.0.0","license":"CPAL-1.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runWithOptions(tmp, "THIRD_PARTY_NOTICES.md", false, true, false); err == nil {
		t.Fatal("expected strict -check-licenses to fail on CPAL-1.0")
	}
	if err := runWithOptions(tmp, "THIRD_PARTY_NOTICES.md", false, true, true); err != nil {
		t.Fatalf("expected -check-licenses -report-only to succeed without error, got: %v", err)
	}
}

func TestCollectGoDepsFollowsLinkedReleaseMatrixAndSkipsUnlinkedModules(t *testing.T) {
	tmp := t.TempDir()
	modsDir := filepath.Join(tmp, "mods")
	repoDir := filepath.Join(tmp, "repo")

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mitText := "MIT License\n\nPermission is hereby granted, free of charge, to any person obtaining a copy without restriction.\n"
	bsdText := "Redistribution and use in source and binary forms, with or without modification, are permitted provided that the following conditions are met:\nNeither the name of the copyright holder nor the names of its contributors may be used to endorse.\n"
	iscText := "Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted, provided that the above copyright notice appears.\n"
	apacheText := "Apache License\nVersion 2.0, January 2004\n"

	writeFile(filepath.Join(modsDir, "indirect", "go.mod"), "module example.com/indirect\n\ngo 1.24\n")
	writeFile(filepath.Join(modsDir, "indirect", "indirect.go"), "package indirect\n\nconst Value = 1\n")
	writeFile(filepath.Join(modsDir, "indirect", "LICENSE"), bsdText)

	writeFile(filepath.Join(modsDir, "common", "go.mod"), "module example.com/common\n\ngo 1.24\n\nrequire example.com/indirect v1.1.0\n\nreplace example.com/indirect => ../indirect\n")
	writeFile(filepath.Join(modsDir, "common", "common.go"), "package common\n\nimport \"example.com/indirect\"\n\nconst Value = indirect.Value\n")
	writeFile(filepath.Join(modsDir, "common", "LICENSE"), mitText)

	writeFile(filepath.Join(modsDir, "winonly", "go.mod"), "module example.com/winonly\n\ngo 1.24\n")
	writeFile(filepath.Join(modsDir, "winonly", "winonly.go"), "package winonly\n\nconst Value = 2\n")
	writeFile(filepath.Join(modsDir, "winonly", "LICENSE"), iscText)

	writeFile(filepath.Join(modsDir, "linuxonly", "go.mod"), "module example.com/linuxonly\n\ngo 1.24\n")
	writeFile(filepath.Join(modsDir, "linuxonly", "linuxonly.go"), "package linuxonly\n\nconst Value = 3\n")
	writeFile(filepath.Join(modsDir, "linuxonly", "LICENSE"), apacheText)

	writeFile(filepath.Join(modsDir, "prodtag", "go.mod"), "module example.com/prodtag\n\ngo 1.24\n")
	writeFile(filepath.Join(modsDir, "prodtag", "prodtag.go"), "package prodtag\n\nconst Value = 4\n")
	writeFile(filepath.Join(modsDir, "prodtag", "LICENSE"), mitText)

	writeFile(filepath.Join(modsDir, "devtag", "go.mod"), "module example.com/devtag\n\ngo 1.24\n")
	writeFile(filepath.Join(modsDir, "devtag", "devtag.go"), "package devtag\n\nconst Value = 5\n")
	writeFile(filepath.Join(modsDir, "devtag", "LICENSE"), mitText)

	writeFile(filepath.Join(repoDir, "go.mod"), `module example.com/app

go 1.24

require (
	example.com/cgoonly v1.0.0
	example.com/common v1.0.0
	example.com/devtag v1.0.0
	example.com/linuxonly v1.0.0
	example.com/prodtag v1.0.0
	example.com/testonly v1.0.0
	example.com/toolonly v1.0.0
	example.com/winonly v1.0.0
)

require example.com/indirect v1.1.0 // indirect

replace (
	example.com/common => ../mods/common
	example.com/devtag => ../mods/devtag
	example.com/indirect => ../mods/indirect
	example.com/linuxonly => ../mods/linuxonly
	example.com/prodtag => ../mods/prodtag
	example.com/winonly => ../mods/winonly
)
`)
	writeFile(filepath.Join(repoDir, "main.go"), "package main\n\nimport _ \"example.com/common\"\n\nfunc main() {}\n")
	writeFile(filepath.Join(repoDir, "win.go"), "//go:build windows\n\npackage main\n\nimport _ \"example.com/winonly\"\n")
	writeFile(filepath.Join(repoDir, "linux.go"), "//go:build linux\n\npackage main\n\nimport _ \"example.com/linuxonly\"\n")
	writeFile(filepath.Join(repoDir, "prod.go"), "//go:build mygo_noinspector\n\npackage main\n\nimport _ \"example.com/prodtag\"\n")
	writeFile(filepath.Join(repoDir, "dev.go"), "//go:build !mygo_noinspector\n\npackage main\n\nimport _ \"example.com/devtag\"\n")
	writeFile(filepath.Join(repoDir, "cgo.go"), "//go:build cgo\n\npackage main\n\nimport _ \"example.com/cgoonly\"\n")
	writeFile(filepath.Join(repoDir, "main_test.go"), "package main\n\nimport _ \"example.com/testonly\"\n")
	writeFile(filepath.Join(repoDir, "tools", "helper", "main.go"), "package main\n\nimport _ \"example.com/toolonly\"\n\nfunc main() {}\n")

	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")

	got, err := collectGoDeps(repoDir)
	if err != nil {
		t.Fatalf("collectGoDeps failed: %v", err)
	}

	want := map[string]struct {
		version string
		role    string
		license string
	}{
		"example.com/common":    {version: "v1.0.0", role: "direct", license: "MIT"},
		"example.com/devtag":    {version: "v1.0.0", role: "direct", license: "MIT"},
		"example.com/indirect":  {version: "v1.1.0", role: "indirect", license: "BSD-3-Clause"},
		"example.com/linuxonly": {version: "v1.0.0", role: "direct", license: "Apache-2.0"},
		"example.com/prodtag":   {version: "v1.0.0", role: "direct", license: "MIT"},
		"example.com/winonly":   {version: "v1.0.0", role: "direct", license: "ISC"},
	}

	if len(got) != len(want) {
		t.Fatalf("got %d Go deps, want %d: %+v", len(got), len(want), got)
	}
	for _, rec := range got {
		w, ok := want[rec.Name]
		if !ok {
			t.Fatalf("unexpected module %q collected (expected unlinked cgo/tool/test modules to be skipped)", rec.Name)
		}
		if rec.Version != w.version || rec.Role != w.role || rec.License != w.license {
			t.Fatalf("module %s = (%s, %s, %s), want (%s, %s, %s)",
				rec.Name, rec.Version, rec.Role, rec.License, w.version, w.role, w.license)
		}
		if len(rec.Files) != 1 {
			t.Fatalf("module %s expected 1 license file, got %d", rec.Name, len(rec.Files))
		}
	}
}
