// @ts-check
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import sitemap from '@astrojs/sitemap';

const BASE = '/armari';
const SITE = 'https://signalridge.github.io';

const LATIN =
	'U+0000-00FF,U+0131,U+0152-0153,U+02BB-02BC,U+02C6,U+02DA,U+02DC,U+0304,U+0308,' +
	'U+0329,U+2000-206F,U+20AC,U+2122,U+2191,U+2193,U+2212,U+2215,U+FEFF,U+FFFD';
const LATIN_EXT =
	'U+0100-02BA,U+02BD-02C5,U+02C7-02CC,U+02CE-02D7,U+02DD-02FF,U+0304,U+0308,U+0329,' +
	'U+1D00-1DBF,U+1E00-1E9F,U+1EF2-1EFF,U+2020,U+20A0-20AB,U+20AD-20C0,U+2113,' +
	'U+2C60-2C7F,U+A720-A7FF';

/** @param {string} family @param {string} weight @param {string} file @param {string} range */
const face = (family, weight, file, range) =>
	`@font-face{font-family:"${family}";font-style:normal;font-weight:${weight};` +
	`font-display:swap;src:url("${BASE}/fonts/${file}") format("woff2-variations");unicode-range:${range}}`;

/** @param {string} file */
const preload = (file) => ({
	tag: /** @type {const} */ ('link'),
	attrs: {
		rel: 'preload',
		href: `${BASE}/fonts/${file}`,
		as: 'font',
		type: 'font/woff2',
		crossorigin: 'anonymous',
	},
});

const head = [
	preload('crimson-pro-latin-wght-normal.woff2'),
	{
		tag: /** @type {const} */ ('style'),
		content: [
			face('Crimson Pro Variable', '200 900', 'crimson-pro-latin-wght-normal.woff2', LATIN),
			face('Crimson Pro Variable', '200 900', 'crimson-pro-latin-ext-wght-normal.woff2', LATIN_EXT),
			// Critical first-frame CSS to prevent FOUC and dual theme-image flash.
			'html{background:#201f1c;color:#ece8e0}' +
			"html[data-theme='light']{background:#ffffff;color:#312f2a}" +
			'svg{max-width:100%;height:auto}' +
			'.site-title img{height:28px;width:auto}' +
			"html[data-theme='light'] .armari-only-dark{display:none}" +
			"html:not([data-theme='light']) .armari-only-light{display:none}",
		].join(''),
	},
];

export default defineConfig({
	site: SITE,
	base: BASE,
	redirects: {
		'/': `${BASE}/en/`,
		'/zh': `${BASE}/zh-cn/`,
	},
	integrations: [
		sitemap({
			filter: (page) => {
				const { pathname } = new URL(page);
				return pathname !== BASE && pathname !== `${BASE}/` && pathname !== `${BASE}/zh` && pathname !== `${BASE}/zh/`;
			},
			i18n: {
				defaultLocale: 'en',
				locales: { en: 'en', 'zh-cn': 'zh-CN', ja: 'ja' },
			},
		}),
		starlight({
			disable404Route: true,
			title: 'armari',
			description: 'A local-first reference manager and PDF reader for research papers.',
			logo: {
				dark: '../docs/assets/brand/armari-wordmark-dark.svg',
				light: '../docs/assets/brand/armari-wordmark-light.svg',
				replacesTitle: true,
			},
			favicon: '/favicon.svg',
			components: {
				Header: './src/components/starlight/Header.astro',
				PageTitle: './src/components/starlight/PageTitle.astro',
				Footer: './src/components/starlight/Footer.astro',
			},
			customCss: ['./src/styles/custom.css'],
			head,
			expressiveCode: {
				themes: ['github-dark-dimmed', 'github-light-default'],
				useStarlightUiThemeColors: true,
				styleOverrides: {
					borderRadius: '0.5rem',
					borderColor: 'var(--sl-color-hairline-light)',
					codeBackground: 'var(--armari-code-bg)',
					codeFontFamily: 'var(--__sl-font-mono)',
					codeFontSize: '0.8125rem',
					codeLineHeight: '1.65',
					codePaddingBlock: '0.95rem',
					codePaddingInline: '1.1rem',
					frames: {
						frameBoxShadowCssValue: 'none',
						editorActiveTabIndicatorTopColor: 'var(--sl-color-text-accent)',
						editorTabBarBackground: 'var(--armari-chrome)',
						editorActiveTabBackground: 'var(--armari-code-bg)',
						terminalBackground: 'var(--armari-code-bg)',
						terminalTitlebarBackground: 'var(--armari-chrome)',
						terminalTitlebarBorderBottomColor: 'var(--sl-color-hairline-light)',
					},
				},
			},
			social: [
				{ icon: 'github', label: 'GitHub', href: 'https://github.com/signalridge/armari' },
			],
			lastUpdated: true,
			defaultLocale: 'en',
			locales: {
				en: { label: 'English', lang: 'en' },
				'zh-cn': { label: '简体中文', lang: 'zh-CN' },
				ja: { label: '日本語', lang: 'ja' },
			},
			sidebar: [
				{
					label: 'Get started',
					translations: { 'zh-CN': '开始使用', ja: 'はじめに' },
					collapsed: false,
					items: [
						{ label: 'Overview', translations: { 'zh-CN': '概览', ja: '概要' }, slug: 'get-started/overview' },
						{ label: 'Installation', translations: { 'zh-CN': '安装', ja: 'インストール' }, slug: 'get-started/installation' },
						{ label: 'Quickstart', translations: { 'zh-CN': '快速上手', ja: 'クイックスタート' }, slug: 'get-started/quickstart' },
						{ label: 'Troubleshooting', translations: { 'zh-CN': '故障排查', ja: 'トラブルシューティング' }, slug: 'get-started/troubleshooting' },
					],
				},
				{
					label: 'Use armari',
					translations: { 'zh-CN': '使用指南', ja: '基本操作' },
					collapsed: false,
					items: [
						{ label: 'Library and import', translations: { 'zh-CN': '文献库与导入', ja: 'ライブラリとインポート' }, slug: 'use/library' },
						{ label: 'PDF reader and annotations', translations: { 'zh-CN': 'PDF 阅读器与批注', ja: 'PDF リーダーと注釈' }, slug: 'use/reader' },
						{ label: 'Search', translations: { 'zh-CN': '检索', ja: '検索' }, slug: 'use/search' },
						{ label: 'Citations and CSL export', translations: { 'zh-CN': '引用与导出', ja: '引用とエクスポート' }, slug: 'use/citations' },
						{ label: 'Citation graph', translations: { 'zh-CN': '引用图谱', ja: '引用グラフ' }, slug: 'use/graph' },
						{ label: 'Discovery and subscriptions', translations: { 'zh-CN': '在线探索与订阅', ja: '文献探索と購読' }, slug: 'use/discover-and-subscriptions' },
						{ label: 'Multi-device sync', translations: { 'zh-CN': '多设备同步', ja: 'マルチデバイス同期' }, slug: 'use/sync' },
					],
				},
				{
					label: 'Configure',
					translations: { 'zh-CN': '配置与隐私', ja: '設定・プライバシー' },
					collapsed: true,
					items: [
						{ label: 'Settings (config.toml)', translations: { 'zh-CN': '配置文件（config.toml）', ja: '設定ファイル (config.toml)' }, slug: 'configure/settings' },
						{ label: 'Privacy and network modes', translations: { 'zh-CN': '隐私与离线模式', ja: 'プライバシーと通信制御' }, slug: 'configure/privacy' },
						{ label: 'AI and parsing services', translations: { 'zh-CN': '解析器与模型服务', ja: 'パーサーと AI サービス' }, slug: 'configure/services' },
						{ label: 'Storage and secrets', translations: { 'zh-CN': '存储与凭据', ja: 'ストレージと認証情報' }, slug: 'configure/storage-and-secrets' },
					],
				},
				{
					label: 'Integrate',
					translations: { 'zh-CN': '集成与自动化', ja: '連携・自動化' },
					collapsed: true,
					items: [
						{ label: 'MCP integration', translations: { 'zh-CN': 'MCP 集成', ja: 'MCP 連携' }, slug: 'integrate/mcp' },
						{ label: 'CLI automation', translations: { 'zh-CN': 'CLI 自动化', ja: 'CLI 自動化' }, slug: 'integrate/cli' },
						{ label: 'Headless server', translations: { 'zh-CN': '无头服务端', ja: 'ヘッドレスサーバー' }, slug: 'integrate/server' },
					],
				},
				{
					label: 'Reference',
					translations: { 'zh-CN': '参考手册', ja: 'リファレンス' },
					collapsed: true,
					items: [
						{ label: 'CLI reference', translations: { 'zh-CN': 'CLI 参考', ja: 'CLI リファレンス' }, slug: 'reference/cli' },
						{ label: 'Operations reference', translations: { 'zh-CN': '操作与工具参考', ja: '操作・ツールリファレンス' }, slug: 'reference/operations' },
						{ label: 'Environment variables', translations: { 'zh-CN': '环境变量', ja: '環境変数' }, slug: 'reference/environment' },
						{ label: 'Files and directories', translations: { 'zh-CN': '文件与目录', ja: 'ファイルとディレクトリ' }, slug: 'reference/files' },
						{ label: 'Changelog', translations: { 'zh-CN': '变更日志', ja: '変更履歴' }, slug: 'changelog' },
					],
				},
				{
					label: 'Resources',
					translations: { 'zh-CN': '资源', ja: 'リソース' },
					collapsed: true,
					items: [
						{
							label: 'GitHub',
							link: 'https://github.com/signalridge/armari',
							attrs: { target: '_blank', rel: 'noopener noreferrer' },
						},
						{
							label: 'llms.txt',
							link: `${SITE}${BASE}/llms.txt`,
							attrs: { target: '_blank', rel: 'noopener noreferrer' },
						},
					],
				},
			],
		}),
	],
});
