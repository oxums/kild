// @ts-check
import starlight from '@astrojs/starlight';
import mermaid from 'astro-mermaid';
import { defineConfig } from 'astro/config';
import starlightLinksValidator from 'starlight-links-validator';
import starlightLlmsTxt from 'starlight-llms-txt';

// Everything a deployer may want to change comes from the environment, so one build config serves
// the public site, a mirror and a preview. `site` must be absolute: llms.txt and the sitemap link with it.
const env = process.env;
const site = env.KILD_SITE_URL || 'https://kild.invalid';
const repo = env.KILD_SITE_REPO || 'https://github.com/oxums/kild';

export default defineConfig({
	site,
	base: env.KILD_SITE_BASE || '/',
	trailingSlash: 'always',
	integrations: [
		// ```mermaid blocks, drawn in the browser in the dark theme. Must come before Starlight.
		mermaid({ theme: 'dark', autoTheme: false }),
		starlight({
			title: 'Kild',
			description: 'Kild is a modular, self-hosted deployment platform in one binary: paste a GitHub URL, get a running service with HTTPS.',
			logo: { src: './src/assets/logo.png', alt: 'Kild' },
			favicon: '/favicon.png',
			social: [{ icon: 'github', label: 'GitHub', href: repo }],
			editLink: { baseUrl: `${repo}/edit/master/site/` },
			lastUpdated: false,
			customCss: [
				'@fontsource-variable/inter',
				'@fontsource-variable/jetbrains-mono',
				'./src/styles/theme.css',
			],
			components: {
				// Dark only, like the dashboard (docs/18-ui-design.md).
				ThemeProvider: './src/components/ThemeProvider.astro',
				ThemeSelect: './src/components/Empty.astro',
				PageTitle: './src/components/PageTitle.astro',
			},
			expressiveCode: { themes: ['github-dark-default'], styleOverrides: { borderRadius: '12px', codeFontFamily: 'var(--sl-font-mono)' } },
			// Groups list their directory (Starlight >= 0.39: autogenerate goes inside `items`).
			sidebar: [
				{ label: 'Getting started', items: [{ autogenerate: { directory: 'getting-started' } }] },
				{ label: 'Concepts', link: '/concepts/' },
				{ label: 'Guides', items: [{ autogenerate: { directory: 'guides' } }] },
				{
					label: 'Reference',
					items: [
						{ label: 'kQL query language', link: '/reference/query-language/' },
						{ label: 'Terraform provider', link: '/reference/terraform/' },
						{ label: 'CLI', collapsed: true, items: [{ autogenerate: { directory: 'reference/cli' } }] },
						{ label: 'Settings', collapsed: true, items: [{ autogenerate: { directory: 'reference/settings' } }] },
						{ label: 'API', collapsed: true, items: [{ autogenerate: { directory: 'reference/api' } }] },
						{ label: 'Components', collapsed: true, items: [{ autogenerate: { directory: 'reference/components' } }] },
					],
				},
			],
			plugins: [
				// Fails `astro build` on any broken internal link or anchor.
				// Local URLs in generated pages are examples (setting docs, flag defaults), not links to check.
				starlightLinksValidator({ errorOnInvalidHashes: true, errorOnLocalLinks: false }),
				starlightLlmsTxt({
					projectName: 'Kild',
					details: [
						'- Every page is also available as Markdown: replace the trailing slash of its URL with `.md` (e.g. `/getting-started/install.md`; the home page is `/index.md`).',
						'- Reference pages (CLI, settings, API, components) are generated from the code and match the release they were built from.',
					].join('\n'),
					// The settings reference is long and mostly UI tuning; keep it out of the small file.
					exclude: ['reference/settings/**'],
					// Drop the "Section titled …" heading anchors from every Markdown output (also the per-page .md).
					customSelectors: { all: ['.sl-anchor-link'] },
				}),
			],
		}),
	],
});
