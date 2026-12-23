export const LANGS = ['en', 'zh-cn', 'ja'] as const;
export type Lang = (typeof LANGS)[number];

export const HTML_LANG: Record<Lang, string> = {
	en: 'en',
	'zh-cn': 'zh-CN',
	ja: 'ja',
};

export const LANG_LABEL: Record<Lang, string> = {
	en: 'English',
	'zh-cn': '简体中文',
	ja: '日本語',
};

export interface FeatureBlock {
	id: string;
	kicker: string;
	title: string;
	body: string;
	detail: string;
	linkLabel: string;
	linkHref: string;
	lightSrc: string;
	darkSrc: string;
	alt: string;
}

export interface DocLinkCard {
	title: string;
	summary: string;
	href: string;
}

export interface InstallTab {
	id: string;
	label: string;
	note: string;
	code: string;
}

export interface HomeCopy {
	metaTitle: string;
	metaDescription: string;
	nav: {
		aria: string;
		docs: string;
		configure: string;
		reference: string;
		github: string;
		themeLight: string;
		themeDark: string;
		langLabel: string;
	};
	hero: {
		eyebrow: string;
		title: string;
		lead: string;
		primaryCta: string;
		secondaryCta: string;
		imageAlt: string;
	};
	featuresHeading: string;
	features: FeatureBlock[];
	install: {
		heading: string;
		lead: string;
		copy: string;
		copied: string;
		tabs: InstallTab[];
		guideLabel: string;
		guideHref: string;
	};
	docsSection: {
		heading: string;
		cards: DocLinkCard[];
	};
	footer: {
		license: string;
		llms: string;
		source: string;
	};
}

export const COPY: Record<Lang, HomeCopy> = {
	en: {
		metaTitle: 'armari — Local-first reference manager and PDF reader',
		metaDescription:
			'Keep PDFs, notes, annotations, and full-text search on your machine in SQLite. One pure-Go binary for macOS, Windows, CLI, MCP, and headless Linux.',
		nav: {
			aria: 'Primary navigation',
			docs: 'Docs',
			configure: 'Privacy & Config',
			reference: 'Reference',
			github: 'GitHub',
			themeLight: 'Switch to light theme',
			themeDark: 'Switch to dark theme',
			langLabel: 'Language',
		},
		hero: {
			eyebrow: 'Offline-first · Pure Go · SQLite',
			title: 'A local-first reference manager and PDF reader.',
			lead: 'armari keeps PDFs, notes, highlights, and full-text indexes on your machine in SQLite. One binary runs the macOS and Windows desktop apps, the CLI, the MCP server, and a headless Linux daemon.',
			primaryCta: 'Read the docs',
			secondaryCta: 'Install',
			imageAlt: 'armari library workspace showing folders, tags, paper list, and metadata inspector',
		},
		featuresHeading: 'Built for reading and retrieval',
		features: [
			{
				id: 'reader',
				kicker: 'PDF Reader',
				title: 'Read, highlight, and take Markdown notes side by side',
				body: 'Pages stream in 256 KiB chunks through an embedded PDFium WebAssembly worker, with system CJK fallback fonts and a toggle between white and warm-dark paper.',
				detail: 'Select text for four-color highlights, capture figure regions as PNGs, or write auto-saved Markdown notes linked to the paper.',
				linkLabel: 'Reader and annotations',
				linkHref: 'use/reader/',
				lightSrc: 'assets/screenshots/reader-light.png',
				darkSrc: 'assets/screenshots/reader-dark.png',
				alt: 'armari PDF reader with outline sidebar, green highlight, and notes panel',
			},
			{
				id: 'search',
				kicker: 'Hybrid Search',
				title: 'Two-stage paper search grounded to exact pages',
				body: 'Every imported paper is parsed locally into a structured document tree and full body text, indexed in SQLite FTS5 plus an optional paper-level vector, and ranked across metadata, full text, and in-paper BM25.',
				detail: 'Filter with tag:ml, year:>=2023, or author:"Y. Bengio", and read matched section snippets with page numbers or outline sub-forests.',
				linkLabel: 'Search syntax and indexing',
				linkHref: 'use/search/',
				lightSrc: 'assets/screenshots/search-light.png',
				darkSrc: 'assets/screenshots/search-dark.png',
				alt: 'armari command and hybrid search palette jumping to matched text',
			},
			{
				id: 'graph',
				kicker: 'Citation Graph',
				title: 'Trace references and citation context across your library',
				body: 'Parsed bibliographies link papers already in your collection so you can inspect citing works, shortest paths, and surrounding citation sentences.',
				detail: 'When a library permits network lookups, you can expand one hop outward through OpenAlex or Semantic Scholar.',
				linkLabel: 'Citation graph guide',
				linkHref: 'use/graph/',
				lightSrc: 'assets/screenshots/graph-light.png',
				darkSrc: 'assets/screenshots/graph-dark.png',
				alt: 'armari local citation graph colored by publication year with neighbor inspector',
			},
			{
				id: 'privacy',
				kicker: 'Privacy & MCP',
				title: 'Offline by default, with scoped access for agents',
				body: 'New libraries start in offline mode and block every outbound HTTP call. Papers marked Private stay out of remote lookups, cloud parsers, and unapproved MCP sessions.',
				detail: 'Connect Claude Code, OpenAI Codex, or Cursor over stdio or Streamable HTTP with read-only search enabled first.',
				linkLabel: 'Privacy and network modes',
				linkHref: 'configure/privacy/',
				lightSrc: 'assets/diagrams/privacy-modes-light.svg',
				darkSrc: 'assets/diagrams/privacy-modes-dark.svg',
				alt: 'armari outbound privacy gate showing offline, no_upstream, identifiers_only, and identifiers_and_title modes',
			},
		],
		install: {
			heading: 'Install armari',
			lead: 'macOS and Windows desktop builds ship via Homebrew Cask, Scoop, and GitHub Releases; Linux headless servers run the static binary or container image.',
			copy: 'Copy',
			copied: 'Copied',
			tabs: [
				{
					id: 'macos',
					label: 'macOS (Homebrew)',
					note: 'Installs armari.app in /Applications and links the armari CLI onto PATH.',
					code: 'brew tap signalridge/tap\nbrew trust signalridge/tap\nbrew install --cask signalridge/tap/armari',
				},
				{
					id: 'windows',
					label: 'Windows (Scoop)',
					note: 'Installs the Windows desktop app and the console CLI, daemon, and MCP binary.',
					code: 'scoop bucket add signalridge https://github.com/signalridge/scoop-bucket\nscoop install signalridge/armari-app\nscoop install signalridge/armari',
				},
				{
					id: 'linux',
					label: 'Linux / Container',
					note: 'Initialize a local library before starting the headless HTTP and MCP daemon.',
					code: 'docker pull ghcr.io/signalridge/armari:latest\n# or with the release tarball:\narmari library init && armari serve',
				},
				{
					id: 'mcp',
					label: 'Claude Code / Codex',
					note: 'Connects over stdio to the running desktop app or auto-starts a background daemon.',
					code: 'claude mcp add --transport stdio armari -- armari mcp',
				},
			],
			guideLabel: 'Full installation guide',
			guideHref: 'get-started/installation/',
		},
		docsSection: {
			heading: 'Documentation',
			cards: [
				{
					title: 'Get started',
					summary: 'System requirements, first-run library setup, quickstart workflow, and armari doctor.',
					href: 'get-started/overview/',
				},
				{
					title: 'Use armari',
					summary: 'PDF and Zotero import, reader annotations, hybrid search, CSL citations, graph, and sync.',
					href: 'use/library/',
				},
				{
					title: 'Configure & privacy',
					summary: 'config.toml settings, four-level network modes, local parsers, and OS keychain secrets.',
					href: 'configure/privacy/',
				},
				{
					title: 'Integrate & reference',
					summary: 'MCP server setup, CLI JSON automation, headless server deployment, and environment variables.',
					href: 'integrate/mcp/',
				},
			],
		},
		footer: {
			license: 'AGPL-3.0-or-later',
			llms: 'llms.txt',
			source: 'GitHub',
		},
	},
	'zh-cn': {
		metaTitle: 'armari — 本地优先的文献管理与 PDF 阅读器',
		metaDescription: '将 PDF、笔记、批注与全文索引保存在本机 SQLite 中。单个纯 Go 二进制同时提供 macOS 与 Windows 桌面应用、命令行、MCP 服务与无头 Linux 服务端。',
		nav: {
			aria: '主导航',
			docs: '文档',
			configure: '配置与隐私',
			reference: '参考',
			github: 'GitHub',
			themeLight: '切换到浅色主题',
			themeDark: '切换到深色主题',
			langLabel: '语言',
		},
		hero: {
			eyebrow: '默认离线 · 纯 Go · SQLite',
			title: '本地优先的文献管理与 PDF 阅读器。',
			lead: 'armari 把 PDF 文件、批注、笔记和全文索引存放在本机 SQLite 中。同一个纯 Go 二进制提供 macOS 与 Windows 桌面应用、命令行工具、MCP 服务以及无头 Linux 服务端。',
			primaryCta: '阅读文档',
			secondaryCta: '安装',
			imageAlt: 'armari 桌面端文献库界面，展示文件夹、标签、论文列表和元数据检查器',
		},
		featuresHeading: '围绕阅读与检索设计',
		features: [
			{
				id: 'reader',
				kicker: 'PDF 阅读器',
				title: '同屏阅读 PDF、做四色高亮并记录 Markdown 笔记',
				body: '内置 PDFium WebAssembly 阅读器按 256 KiB 分片流式加载页面，自动匹配系统 CJK 回退字体，并支持在深色模式下单独切换白纸或暖暗纸面。',
				detail: '划词即可添加高亮或下划线，框选图表保存为图像批注，右侧面板随时撰写自动保存的 Markdown 笔记。',
				linkLabel: '阅读器与批注说明',
				linkHref: 'use/reader/',
				lightSrc: 'assets/screenshots/reader-light.png',
				darkSrc: 'assets/screenshots/reader-dark.png',
				alt: 'armari PDF 阅读器界面，显示目录大纲、绿色高亮和右侧笔记面板',
			},
			{
				id: 'search',
				kicker: '混合检索',
				title: '两阶段论文级检索，直达对应 PDF 页码',
				body: '导入的论文会在本地解析为结构化文档树与全文，写入 SQLite FTS5 与可选论文级语义向量，再综合元数据、正文与篇内 BM25 精排。',
				detail: '支持 tag:ml、year:>=2023、author:"Y. Bengio" 等结构化过滤，返回带章节上下文与页码的原文片段或目录子树。',
				linkLabel: '检索语法与索引机制',
				linkHref: 'use/search/',
				lightSrc: 'assets/screenshots/search-light.png',
				darkSrc: 'assets/screenshots/search-dark.png',
				alt: 'armari 命令与混合检索面板，显示命中的论文章节与跳转定位',
			},
			{
				id: 'graph',
				kicker: '引用图谱',
				title: '在本地文献库中追踪参考文献与引用上下文',
				body: '从 PDF 参考文献解析出的引文关系会自动关联库内已有论文，可查看引用链、最短路径及所在段落语境。',
				detail: '当文献库开启联网权限时，还可按需经由 OpenAlex 或 Semantic Scholar 扩展一跳邻接文献。',
				linkLabel: '引用图谱说明',
				linkHref: 'use/graph/',
				lightSrc: 'assets/screenshots/graph-light.png',
				darkSrc: 'assets/screenshots/graph-dark.png',
				alt: 'armari 本地引用图谱，按发表年份着色并展示相邻文献与上下文',
			},
			{
				id: 'privacy',
				kicker: '隐私闸门与 MCP',
				title: '默认禁止出站请求，按库授予外部与代理权限',
				body: '新建文献库默认处于 offline 模式，拦截一切外发 HTTP 请求。标记为私密（Private）的文献不会进入元数据补全、远程解析器或未授权的 MCP 响应。',
				detail: '可通过 stdio 或 Streamable HTTP 接入 Claude Code、OpenAI Codex 与 Cursor，默认仅开启只读检索。',
				linkLabel: '隐私与网络模式',
				linkHref: 'configure/privacy/',
				lightSrc: 'assets/diagrams/privacy-modes-light.svg',
				darkSrc: 'assets/diagrams/privacy-modes-dark.svg',
				alt: 'armari 四级出站隐私控制示意图',
			},
		],
		install: {
			heading: '安装 armari',
			lead: 'macOS 与 Windows 可通过 Homebrew Cask、Scoop 或 GitHub Releases 安装；Linux 服务端提供静态二进制与容器镜像。',
			copy: '复制',
			copied: '已复制',
			tabs: [
				{
					id: 'macos',
					label: 'macOS (Homebrew)',
					note: '安装 armari.app 到 /Applications，并将 armari 命令链接到 PATH。',
					code: 'brew tap signalridge/tap\nbrew trust signalridge/tap\nbrew install --cask signalridge/tap/armari',
				},
				{
					id: 'windows',
					label: 'Windows (Scoop)',
					note: '分别安装 Windows 桌面端与控制台 CLI、服务端及 MCP 二进制。',
					code: 'scoop bucket add signalridge https://github.com/signalridge/scoop-bucket\nscoop install signalridge/armari-app\nscoop install signalridge/armari',
				},
				{
					id: 'linux',
					label: 'Linux / 容器',
					note: '先初始化默认文献库，再启动无头 HTTP 与 MCP 守护进程。',
					code: 'docker pull ghcr.io/signalridge/armari:latest\n# 或下载发布包后执行：\narmari library init && armari serve',
				},
				{
					id: 'mcp',
					label: 'Claude Code / Codex',
					note: '经由 stdio 连接运行中的桌面端，未启动桌面端时自动拉起无窗口守护进程。',
					code: 'claude mcp add --transport stdio armari -- armari mcp',
				},
			],
			guideLabel: '查看完整安装文档',
			guideHref: 'get-started/installation/',
		},
		docsSection: {
			heading: '文档目录',
			cards: [
				{
					title: '开始使用',
					summary: '系统要求、首次初始化向导、快速上手流程与 armari doctor 自检。',
					href: 'get-started/overview/',
				},
				{
					title: '使用指南',
					summary: 'PDF 与 Zotero 迁移导入、阅读批注、混合检索、CSL 引用导出、引用图谱与同步。',
					href: 'use/library/',
				},
				{
					title: '配置与隐私',
					summary: 'config.toml 配置项、四级网络模式、本地或云端解析模型以及钥匙串凭据管理。',
					href: 'configure/privacy/',
				},
				{
					title: '集成与参考',
					summary: 'MCP 接入、命令行 JSON 脚本、无头服务器部署以及环境变量与目录布局。',
					href: 'integrate/mcp/',
				},
			],
		},
		footer: {
			license: 'AGPL-3.0-or-later',
			llms: 'llms.txt',
			source: 'GitHub',
		},
	},
	ja: {
		metaTitle: 'armari — ローカルファーストの文献管理・PDF リーダー',
		metaDescription: 'PDF、ノート、注釈、全文検索インデックスを手元の SQLite に保管します。単一の Pure Go バイナリで macOS・Windows デスクトップ版、CLI、MCP、ヘッドレス Linux サーバーとして動作します。',
		nav: {
			aria: 'メインナビゲーション',
			docs: 'ドキュメント',
			configure: '設定とプライバシー',
			reference: 'リファレンス',
			github: 'GitHub',
			themeLight: 'ライトテーマへ切り替え',
			themeDark: 'ダークテーマへ切り替え',
			langLabel: '言語',
		},
		hero: {
			eyebrow: '既定でオフライン · Pure Go · SQLite',
			title: 'ローカルファーストの文献管理・PDF リーダー。',
			lead: 'armari は PDF、ノート、ハイライト、全文検索インデックスを端末内の SQLite に保管します。単一のバイナリで macOS・Windows デスクトップ版、CLI、MCP サーバー、ヘッドレス Linux デーモンを提供できます。',
			primaryCta: 'ドキュメントを読む',
			secondaryCta: 'インストール',
			imageAlt: 'armari のライブラリ画面。フォルダー、タグ、論文一覧、メタデータパネルを表示',
		},
		featuresHeading: '精読と検索のための設計',
		features: [
			{
				id: 'reader',
				kicker: 'PDF リーダー',
				title: 'PDF 閲覧、4 色ハイライト、Markdown ノートを一画面で',
				body: '内蔵の PDFium WebAssembly リーダーが 256 KiB 単位でページを読み込みます。システムの日本語フォントフォールバックに対応し、白紙とウォームダークの紙面を切り替えられます。',
				detail: 'テキスト選択による注釈、図表の領域キャプチャ、論文に紐づく自動保存の Markdown ノートを備えています。',
				linkLabel: 'リーダーと注釈',
				linkHref: 'use/reader/',
				lightSrc: 'assets/screenshots/reader-light.png',
				darkSrc: 'assets/screenshots/reader-dark.png',
				alt: 'armari の PDF リーダー。目次、緑色のハイライト、ノートパネルを表示',
			},
			{
				id: 'search',
				kicker: 'ハイブリッド検索',
				title: '2 段階の論文検索で該当 PDF ページへ移動',
				body: '取り込んだ PDF を端末内で構造化ドキュメントツリーと本文に解析し、SQLite FTS5 と任意の論文単位ベクトルで索引付けしたうえでメタデータ・本文・論文内 BM25 を統合順位付けします。',
				detail: 'tag:ml や year:>=2023、author:"Y. Bengio" で絞り込み、セクション文脈とページ番号付きのスニペットや目次サブフォレストを取得できます。',
				linkLabel: '検索構文とインデックス',
				linkHref: 'use/search/',
				lightSrc: 'assets/screenshots/search-light.png',
				darkSrc: 'assets/screenshots/search-dark.png',
				alt: 'armari のコマンド・ハイブリッド検索パレット',
			},
			{
				id: 'graph',
				kicker: '引用グラフ',
				title: '所蔵論文間の引用関係と文脈をたどる',
				body: 'PDF の参考文献から抽出したリンクでライブラリ内の論文を結び、被引用関係、最短経路、引用文脈を確認できます。',
				detail: '外部通信を許可したライブラリでは、OpenAlex や Semantic Scholar から 1 ホップ先の関連文献も展開できます。',
				linkLabel: '引用グラフの使い方',
				linkHref: 'use/graph/',
				lightSrc: 'assets/screenshots/graph-light.png',
				darkSrc: 'assets/screenshots/graph-dark.png',
				alt: 'armari の引用グラフ画面。発行年別の配色と隣接文献インスペクターを表示',
			},
			{
				id: 'privacy',
				kicker: 'プライバシーと MCP',
				title: '既定で通信遮断。エージェントにはライブラリ単位で権限付与',
				body: '新規ライブラリは offline モードで始まり、外部への HTTP 通信を行いません。Private に設定した論文は外部照会やクラウドパーサー、未許可の MCP 応答から除外されます。',
				detail: 'Claude Code、OpenAI Codex、Cursor から stdio または Streamable HTTP で接続でき、初期状態では読み取り専用検索のみ有効です。',
				linkLabel: 'プライバシーと通信制御',
				linkHref: 'configure/privacy/',
				lightSrc: 'assets/diagrams/privacy-modes-light.svg',
				darkSrc: 'assets/diagrams/privacy-modes-dark.svg',
				alt: 'armari の送信プライバシーゲート図',
			},
		],
		install: {
			heading: 'インストール',
			lead: 'macOS・Windows 版は Homebrew Cask、Scoop、GitHub Releases から導入できます。Linux 向けには静的バイナリとコンテナイメージを用意しています。',
			copy: 'コピー',
			copied: 'コピー済み',
			tabs: [
				{
					id: 'macos',
					label: 'macOS (Homebrew)',
					note: '/Applications に armari.app を配置し、armari CLI を PATH へリンクします。',
					code: 'brew tap signalridge/tap\nbrew trust signalridge/tap\nbrew install --cask signalridge/tap/armari',
				},
				{
					id: 'windows',
					label: 'Windows (Scoop)',
					note: 'Windows デスクトップアプリとコンソール CLI・サーバー・MCP バイナリを導入します。',
					code: 'scoop bucket add signalridge https://github.com/signalridge/scoop-bucket\nscoop install signalridge/armari-app\nscoop install signalridge/armari',
				},
				{
					id: 'linux',
					label: 'Linux / コンテナ',
					note: 'ヘッドレスの HTTP / MCP デーモンを起動する前にライブラリを初期化します。',
					code: 'docker pull ghcr.io/signalridge/armari:latest\n# またはリリースバイナリで実行:\narmari library init && armari serve',
				},
				{
					id: 'mcp',
					label: 'Claude Code / Codex',
					note: '起動中のデスクトップ版へ stdio で接続し、未起動時はヘッドレスデーモンを自動起動します。',
					code: 'claude mcp add --transport stdio armari -- armari mcp',
				},
			],
			guideLabel: 'インストール手順の詳細',
			guideHref: 'get-started/installation/',
		},
		docsSection: {
			heading: 'ドキュメント',
			cards: [
				{
					title: 'はじめに',
					summary: '動作要件、初期セットアップ、クイックスタート、armari doctor による診断。',
					href: 'get-started/overview/',
				},
				{
					title: '基本操作',
					summary: 'PDF や Zotero からのインポート、リーダー注釈、検索、CSL 引用出力、引用グラフ、同期。',
					href: 'use/library/',
				},
				{
					title: '設定・プライバシー',
					summary: 'config.toml の設定項目、4 段階の通信モード、ローカルパーサー、認証情報の保管。',
					href: 'configure/privacy/',
				},
				{
					title: '連携・リファレンス',
					summary: 'MCP 連携、CLI 自動化、ヘッドレスサーバー運用、環境変数とディレクトリ構成。',
					href: 'integrate/mcp/',
				},
			],
		},
		footer: {
			license: 'AGPL-3.0-or-later',
			llms: 'llms.txt',
			source: 'GitHub',
		},
	},
};
