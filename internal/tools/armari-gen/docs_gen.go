package main

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/transport/cli"
	"github.com/signalridge/armari/internal/transport/serve"
)

type docsLocaleStrings struct {
	Title               string
	GeneratedNotice     string
	Intro               string
	StandaloneHeading   string
	StandaloneIntro     string
	StandaloneCols      [3]string
	OperationsHeading   string
	OperationsIntro     string
	OperationCols       [7]string
	ExitCodesHeading    string
	ExitCodesIntro      string
	ExitCodeCols        [3]string
	RelatedHeading      string
	RelatedCLI          string
	RelatedCLIGuide     string
	RelatedMCP          string
	SummaryLine         string
	LocalOnlyMCP        string
	LocalOnlyHTTP       string
	LocalOnlyBoth       string
	ExitJobNotSucceeded string
}

var docsStrings = map[string]docsLocaleStrings{
	"en": {
		Title:               "Operations & CLI reference",
		GeneratedNotice:     "This page is generated from the operation registry, Cobra command tree, and error specification by `internal/tools/armari-gen`. Do not edit it by hand.",
		Intro:               "Complete list of standalone CLI commands, registry-backed operations (CLI commands and MCP tools), flags, and exit codes. Descriptions are sourced directly from the code.",
		StandaloneHeading:   "Standalone CLI commands",
		StandaloneIntro:     "Built-in CLI commands implemented outside the operation registry (plus top-level `search` alias for `paper search`).",
		StandaloneCols:      [3]string{"Command", "Flags", "Description"},
		OperationsHeading:   "Operation groups",
		OperationsIntro:     "Operations grouped by noun. All CLI commands also accept global flags (`--json`, `-q`, `-L`, `--data`, `--config`, `--dry-run`, `--input`, etc.).",
		OperationCols:       [7]string{"Operation", "CLI command", "MCP tool", "Effect", "Local only", "Flags", "Description"},
		ExitCodesHeading:    "Exit codes",
		ExitCodesIntro:      "Process exit codes mapped from `internal/platform/errs`.",
		ExitCodeCols:        [3]string{"Exit code", "HTTP status", "Codes"},
		RelatedHeading:      "Related pages",
		RelatedCLI:          "[CLI reference](cli.md): global flags and command group overview.",
		RelatedCLIGuide:     "[CLI automation](../integrate/cli.md): scripting patterns and JSON I/O.",
		RelatedMCP:          "[MCP integration](../integrate/mcp.md): stdio/HTTP clients and permission policies.",
		SummaryLine:         "**Totals:** %d operations across %d nouns (%d MCP tools: %d read-only, %d write/network, %d local-only on MCP).",
		LocalOnlyMCP:        "MCP",
		LocalOnlyHTTP:       "HTTP",
		LocalOnlyBoth:       "MCP, HTTP",
		ExitJobNotSucceeded: "`job wait` / `--wait` finished with `failed` or `canceled`",
	},
	"zh": {
		Title:               "操作与 CLI 完整参考",
		GeneratedNotice:     "本页由 `internal/tools/armari-gen` 根据操作注册表、Cobra 命令树与错误码规范自动生成，请勿手工修改。字段说明取自源码，保留英文。",
		Intro:               "汇总独立 CLI 命令、注册表操作（CLI 命令与 MCP 工具）、命令行参数及退出码。",
		StandaloneHeading:   "独立 CLI 命令",
		StandaloneIntro:     "注册表之外的内置 CLI 命令（含 `paper search` 的顶层别名 `search`）。",
		StandaloneCols:      [3]string{"命令", "参数", "说明"},
		OperationsHeading:   "操作分组",
		OperationsIntro:     "按名词分组列出全部操作。所有 CLI 命令均支持全局参数（`--json`、`-q`、`-L`、`--data`、`--config`、`--dry-run`、`--input` 等）。",
		OperationCols:       [7]string{"操作名", "CLI 命令", "MCP 工具", "类型", "仅限本机", "参数", "说明"},
		ExitCodesHeading:    "退出码",
		ExitCodesIntro:      "由 `internal/platform/errs` 映射的进程退出码。",
		ExitCodeCols:        [3]string{"退出码", "HTTP 状态", "错误 / 警告码"},
		RelatedHeading:      "相关文档",
		RelatedCLI:          "[命令行参考](cli.md)：全局参数与命令分组概览。",
		RelatedCLIGuide:     "[CLI 使用指南](../integrate/cli.md)：脚本用法与 JSON 输出。",
		RelatedMCP:          "[MCP 接入](../integrate/mcp.md)：客户端配置与分权策略。",
		SummaryLine:         "**总计：** %d 个操作，覆盖 %d 个名词分组（%d 个 MCP 工具：%d 个只读，%d 个写入/联网，%d 个 MCP 仅限本机）。",
		LocalOnlyMCP:        "MCP",
		LocalOnlyHTTP:       "HTTP",
		LocalOnlyBoth:       "MCP、HTTP",
		ExitJobNotSucceeded: "`job wait` / `--wait` 等待的后台任务以 `failed` 或 `canceled` 结束",
	},
	"ja": {
		Title:               "操作・CLI リファレンス一覧",
		GeneratedNotice:     "このページは `internal/tools/armari-gen` が操作レジストリ、Cobra コマンドツリー、エラー定義から自動生成します。手で編集しないでください。説明文はコード由来のため英語のままです。",
		Intro:               "スタンドアロン CLI コマンド、レジストリ操作（CLI コマンドと MCP ツール）、フラグ、終了コードの完全な一覧です。",
		StandaloneHeading:   "スタンドアロン CLI コマンド",
		StandaloneIntro:     "操作レジストリ外の組み込み CLI コマンド（および `paper search` のエイリアス `search`）。",
		StandaloneCols:      [3]string{"コマンド", "フラグ", "説明"},
		OperationsHeading:   "操作グループ",
		OperationsIntro:     "名詞ごとの操作一覧です。すべての CLI コマンドはグローバルフラグ（`--json`、`-q`、`-L`、`--data`、`--config`、`--dry-run`、`--input` など）を受け付けます。",
		OperationCols:       [7]string{"操作名", "CLI コマンド", "MCP ツール", "種別", "ローカル限定", "フラグ", "説明"},
		ExitCodesHeading:    "終了コード",
		ExitCodesIntro:      "`internal/platform/errs` に定義された終了コード対応表です。",
		ExitCodeCols:        [3]string{"終了コード", "HTTP ステータス", "コード"},
		RelatedHeading:      "関連ページ",
		RelatedCLI:          "[CLI リファレンス](cli.md): グローバルフラグとコマンド群の概要。",
		RelatedCLIGuide:     "[CLI ガイド](../integrate/cli.md): スクリプト連携と JSON 入出力。",
		RelatedMCP:          "[MCP 連携](../integrate/mcp.md): クライアント設定と権限制御。",
		SummaryLine:         "**合計:** %d 操作 / %d グループ（MCP ツール %d 件: 読み取り専用 %d、書き込み・通信 %d、MCP ローカル限定 %d）。",
		LocalOnlyMCP:        "MCP",
		LocalOnlyHTTP:       "HTTP",
		LocalOnlyBoth:       "MCP, HTTP",
		ExitJobNotSucceeded: "`job wait` / `--wait` 対象のジョブが `failed` または `canceled` で終了",
	},
}

func generateOperationsDocs(reg *op.Registry) (map[string][]byte, error) {
	root, flags, err := cli.NewRootCommand(cli.Options{
		Registry: reg,
		Version:  "0.0.0-dev",
	})
	if err != nil {
		return nil, fmt.Errorf("build CLI root command: %w", err)
	}
	root.AddCommand(serve.NewCommand(reg, flags, "0.0.0-dev", ""))

	entries := reg.List()
	opSet := make(map[string]bool, len(entries))
	cliCmdMap := make(map[string]*cobra.Command, len(entries))
	for _, e := range entries {
		opSet[e.Spec.Name] = true
		if noun, verb, ok := op.ParseName(e.Spec.Name); ok {
			if cmd := findSubcommand(root, noun, verb); cmd != nil {
				cliCmdMap[e.Spec.Name] = cmd
			}
		}
	}

	standaloneRows := collectStandaloneCommands(root, reg, opSet)
	nounGroups, stats := groupOperationsByNoun(entries)
	exitRows := buildExitCodeRows()

	out := make(map[string][]byte, len(docsStrings))
	for loc, s := range docsStrings {
		out[loc] = renderOperationsDoc(loc, s, standaloneRows, nounGroups, stats, cliCmdMap, exitRows)
	}
	return out, nil
}

type standaloneRow struct {
	Command string
	Flags   string
	Short   string
}

func collectStandaloneCommands(root *cobra.Command, reg *op.Registry, opSet map[string]bool) []standaloneRow {
	aliasPaths := make(map[string]bool)
	for _, e := range reg.List() {
		for _, m := range e.Spec.CLICommands {
			aliasPaths[m.Noun+" "+m.Verb] = true
		}
	}

	var rows []standaloneRow
	var walk func(cmd *cobra.Command, prefix string)
	walk = func(cmd *cobra.Command, prefix string) {
		subs := cmd.Commands()
		sort.Slice(subs, func(i, j int) bool { return subs[i].Name() < subs[j].Name() })
		for _, sub := range subs {
			if sub.Hidden || sub.Name() == "help" {
				continue
			}
			fullName := sub.Name()
			if prefix != "" {
				fullName = prefix + " " + sub.Name()
			}
			// Skip op-generated leaf commands unless it's the top-level `search` alias.
			parts := strings.Split(fullName, " ")
			if len(parts) == 2 {
				opName := parts[0] + "." + parts[1]
				if opSet[opName] || aliasPaths[fullName] {
					continue
				}
			}
			if sub.HasSubCommands() && sub.Name() != "search" {
				// Record parent if it has its own subcommands that are standalone.
				if sub.Name() == "completion" {
					rows = append(rows, standaloneRow{
						Command: "armari " + sub.Use,
						Flags:   formatLocalFlags(sub, false),
						Short:   sub.Short,
					})
					continue
				}
				walk(sub, fullName)
				continue
			}
			use := sub.Use
			if prefix != "" {
				use = prefix + " " + sub.Use
			}
			rows = append(rows, standaloneRow{
				Command: "armari " + use,
				Flags:   formatLocalFlags(sub, false),
				Short:   sub.Short,
			})
		}
	}
	walk(root, "")
	return rows
}

type nounStats struct {
	TotalOps     int
	Nouns        int
	MCPTotal     int
	MCPRead      int
	MCPWriteNet  int
	MCPLocalOnly int
}

type nounGroup struct {
	Noun string
	Ops  []*op.Operation
}

func groupOperationsByNoun(entries []*op.Operation) ([]nounGroup, nounStats) {
	byNoun := make(map[string][]*op.Operation)
	var st nounStats
	st.TotalOps = len(entries)
	for _, e := range entries {
		noun, _, ok := op.ParseName(e.Spec.Name)
		if !ok {
			noun = e.Spec.Name
		}
		byNoun[noun] = append(byNoun[noun], e)
		if e.Spec.Surfaces.MCP.Mode != op.SurfaceOff {
			st.MCPTotal++
			if e.Spec.Effect == op.EffectRead {
				st.MCPRead++
			} else {
				st.MCPWriteNet++
			}
			if e.Spec.Surfaces.MCP.Mode == op.SurfaceLocalOnly {
				st.MCPLocalOnly++
			}
		}
	}
	nouns := make([]string, 0, len(byNoun))
	for n := range byNoun {
		nouns = append(nouns, n)
	}
	sort.Strings(nouns)
	st.Nouns = len(nouns)

	groups := make([]nounGroup, 0, len(nouns))
	for _, n := range nouns {
		opsList := byNoun[n]
		sort.Slice(opsList, func(i, j int) bool { return opsList[i].Spec.Name < opsList[j].Spec.Name })
		groups = append(groups, nounGroup{Noun: n, Ops: opsList})
	}
	return groups, st
}

func findSubcommand(root *cobra.Command, noun, verb string) *cobra.Command {
	for _, p := range root.Commands() {
		if p.Name() == noun {
			for _, c := range p.Commands() {
				if c.Name() == verb {
					return c
				}
			}
		}
	}
	return nil
}

func formatLocalFlags(cmd *cobra.Command, skipInput bool) string {
	if cmd == nil {
		return "—"
	}
	var names []string
	cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		if skipInput && f.Name == "input" {
			return
		}
		names = append(names, "`--"+f.Name+"`")
	})
	if len(names) == 0 {
		return "—"
	}
	return strings.Join(names, ", ")
}

type exitCodeRow struct {
	ExitCode   int
	HTTPStatus string
	Codes      string
}

func buildExitCodeRows() []exitCodeRow {
	all := errs.AllCodes()
	byExit := make(map[int][]errs.CodeSpec)
	for _, spec := range all {
		byExit[spec.CLIExit] = append(byExit[spec.CLIExit], spec)
	}
	exitKeys := make([]int, 0, len(byExit)+1)
	for k := range byExit {
		exitKeys = append(exitKeys, k)
	}
	if _, ok := byExit[errs.CLIExitJobNotSucceeded]; !ok {
		exitKeys = append(exitKeys, errs.CLIExitJobNotSucceeded)
	}
	sort.Ints(exitKeys)

	rows := make([]exitCodeRow, 0, len(exitKeys))
	for _, code := range exitKeys {
		if code == errs.CLIExitJobNotSucceeded {
			rows = append(rows, exitCodeRow{
				ExitCode:   code,
				HTTPStatus: "—",
				Codes:      "JOB_NOT_SUCCEEDED",
			})
			continue
		}
		specs := byExit[code]
		sort.Slice(specs, func(i, j int) bool { return specs[i].Code < specs[j].Code })
		statusSet := make(map[int]bool)
		var statusList []int
		var codeNames []string
		for _, sp := range specs {
			codeNames = append(codeNames, "`"+string(sp.Code)+"`")
			if sp.HTTPStatus > 0 && !statusSet[sp.HTTPStatus] {
				statusSet[sp.HTTPStatus] = true
				statusList = append(statusList, sp.HTTPStatus)
			}
		}
		sort.Ints(statusList)
		statusStrs := make([]string, len(statusList))
		for i, st := range statusList {
			statusStrs[i] = fmt.Sprintf("`%d`", st)
		}
		rows = append(rows, exitCodeRow{
			ExitCode:   code,
			HTTPStatus: strings.Join(statusStrs, ", "),
			Codes:      strings.Join(codeNames, ", "),
		})
	}
	return rows
}

func renderOperationsDoc(
	_ string,
	s docsLocaleStrings,
	standaloneRows []standaloneRow,
	nounGroups []nounGroup,
	stats nounStats,
	cliCmdMap map[string]*cobra.Command,
	exitRows []exitCodeRow,
) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# %s\n\n", s.Title)
	fmt.Fprintf(&b, "> %s\n\n", s.GeneratedNotice)
	fmt.Fprintf(&b, "%s\n\n", s.Intro)
	fmt.Fprintf(&b, s.SummaryLine+"\n\n", stats.TotalOps, stats.Nouns, stats.MCPTotal, stats.MCPRead, stats.MCPWriteNet, stats.MCPLocalOnly)

	fmt.Fprintf(&b, "## %s\n\n", s.StandaloneHeading)
	fmt.Fprintf(&b, "%s\n\n", s.StandaloneIntro)
	fmt.Fprintf(&b, "| %s | %s | %s |\n", s.StandaloneCols[0], s.StandaloneCols[1], s.StandaloneCols[2])
	fmt.Fprintf(&b, "|---|---|---|\n")
	for _, r := range standaloneRows {
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", escapeMD(r.Command), r.Flags, escapeMD(r.Short))
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "## %s\n\n", s.OperationsHeading)
	fmt.Fprintf(&b, "%s\n\n", s.OperationsIntro)
	for _, g := range nounGroups {
		fmt.Fprintf(&b, "### `%s`\n\n", g.Noun)
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			s.OperationCols[0], s.OperationCols[1], s.OperationCols[2],
			s.OperationCols[3], s.OperationCols[4], s.OperationCols[5], s.OperationCols[6])
		fmt.Fprintf(&b, "|---|---|---|---|---|---|---|\n")
		for _, e := range g.Ops {
			cliCell := "—"
			if e.Spec.Surfaces.CLI.Mode != op.SurfaceOff {
				if noun, verb, ok := op.ParseName(e.Spec.Name); ok {
					cliCell = fmt.Sprintf("`armari %s %s`", noun, verb)
					for _, m := range e.Spec.CLICommands {
						cliCell += fmt.Sprintf(", `armari %s %s`", m.Noun, m.Verb)
					}
					if e.Spec.Name == "paper.search" {
						cliCell += ", `armari search`"
					}
				}
			}
			mcpCell := "—"
			if e.Spec.Surfaces.MCP.Mode != op.SurfaceOff && e.Spec.MCPTool != "" {
				mcpCell = fmt.Sprintf("`%s`", e.Spec.MCPTool)
			}
			localCell := "—"
			mcpLocal := e.Spec.Surfaces.MCP.Mode == op.SurfaceLocalOnly
			httpLocal := e.Spec.Surfaces.HTTP.Mode == op.SurfaceLocalOnly
			switch {
			case mcpLocal && httpLocal:
				localCell = s.LocalOnlyBoth
			case mcpLocal:
				localCell = s.LocalOnlyMCP
			case httpLocal:
				localCell = s.LocalOnlyHTTP
			}
			flagsCell := "—"
			if e.Spec.Surfaces.CLI.Mode != op.SurfaceOff {
				flagsCell = formatLocalFlags(cliCmdMap[e.Spec.Name], true)
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s | `%s` | %s | %s | %s |\n",
				e.Spec.Name, cliCell, mcpCell, e.Spec.Effect, localCell, flagsCell, escapeMD(e.Spec.Description))
		}
		fmt.Fprintf(&b, "\n")
	}

	fmt.Fprintf(&b, "## %s\n\n", s.ExitCodesHeading)
	fmt.Fprintf(&b, "%s\n\n", s.ExitCodesIntro)
	fmt.Fprintf(&b, "| %s | %s | %s |\n", s.ExitCodeCols[0], s.ExitCodeCols[1], s.ExitCodeCols[2])
	fmt.Fprintf(&b, "|---|---|---|\n")
	for _, r := range exitRows {
		codes := r.Codes
		if codes == "JOB_NOT_SUCCEEDED" {
			codes = s.ExitJobNotSucceeded
		}
		fmt.Fprintf(&b, "| `%d` | %s | %s |\n", r.ExitCode, r.HTTPStatus, codes)
	}
	fmt.Fprintf(&b, "\n")

	fmt.Fprintf(&b, "## %s\n\n", s.RelatedHeading)
	fmt.Fprintf(&b, "- %s\n", s.RelatedCLI)
	fmt.Fprintf(&b, "- %s\n", s.RelatedCLIGuide)
	fmt.Fprintf(&b, "- %s\n", s.RelatedMCP)

	return b.Bytes()
}

func escapeMD(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.TrimSpace(s)
}
