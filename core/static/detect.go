package static

import "strings"

// Detected is a repository's static build, proposed from its framework.
type Detected struct {
	Framework       string   `json:"framework,omitempty" doc:"As the builder names it: vite, astro, next…; empty when none was found."`
	BuildCommand    string   `json:"buildCommand,omitempty"`
	InstallCommand  string   `json:"installCommand,omitempty" doc:"Empty: Kild picks the package manager from the lock file."`
	OutputDirectory string   `json:"outputDirectory"`
	Notes           []string `json:"notes,omitempty" doc:"What to check before the first deploy."`
}

// outputs are frameworks' default output folders.
var outputs = map[string]string{
	"vite": "dist", "astro": "dist", "vue": "dist", "vue-cli": "dist", "solid": "dist", "solid-start": ".output/public", "qwik": "dist", "preact": "dist", "lit": "dist", "parcel": "dist",
	"angular": "dist", "ember": "dist", "svelte": "public", "sveltekit": "build", "svelte-kit": "build",
	"next": "out", "nextjs": "out", "nuxt": ".output/public", "nuxtjs": ".output/public", "remix": "build/client", "react-router": "build/client",
	"cra": "build", "create-react-app": "build", "react-scripts": "build", "docusaurus": "build", "gatsby": "public", "hugo": "public",
	"eleventy": "_site", "11ty": "_site", "jekyll": "_site", "hexo": "public", "vitepress": ".vitepress/dist", "vuepress": "docs/.vuepress/dist",
	"mkdocs": "site", "storybook": "storybook-static", "zola": "public", "mdbook": "book", "slidev": "dist", "redwood": "web/dist",
}

// buildCommands are what to run when the builder proposed none.
var buildCommands = map[string]string{
	"hugo": "hugo --minify", "jekyll": "bundle exec jekyll build", "mkdocs": "mkdocs build", "zola": "zola build", "mdbook": "mdbook build",
	"nuxt": "npx nuxi generate", "nuxtjs": "npx nuxi generate",
}

// Propose maps a builder's detection (framework, build and install
// commands) to a static build.
func Propose(framework, build, install string) Detected {
	f := strings.ToLower(strings.TrimSpace(framework))
	d := Detected{Framework: framework, BuildCommand: strings.TrimSpace(build), InstallCommand: strings.TrimSpace(install), OutputDirectory: DefaultOutput}
	if o, ok := outputs[f]; ok {
		d.OutputDirectory = o
	}
	if d.BuildCommand == "" {
		d.BuildCommand = buildCommands[f]
	}
	switch f {
	case "next", "nextjs":
		d.Notes = append(d.Notes, "Next.js builds a static site only with output: 'export' in next.config.js; without it the build has no out folder. Pages that need a server (API routes, server actions) need a service instead.")
	case "nuxt", "nuxtjs":
		d.Notes = append(d.Notes, "Nuxt builds a static site with nuxi generate; pages that need a server need a service instead.")
	case "remix", "react-router", "sveltekit", "svelte-kit", "solid-start":
		d.Notes = append(d.Notes, framework+" builds a static site only with its static or prerender adapter; check its docs, or deploy it as a service.")
	case "hugo", "jekyll", "mkdocs", "zola", "mdbook":
		d.Notes = append(d.Notes, framework+" is not in the default build image (Node). Set Settings > Build > Build image to one that has it, e.g. "+map[string]string{
			"hugo": "hugomods/hugo", "jekyll": "ruby:3.3", "mkdocs": "squidfunk/mkdocs-material", "zola": "ghcr.io/getzola/zola", "mdbook": "rust:1"}[f]+".")
	case "":
		if d.BuildCommand == "" {
			d.Notes = append(d.Notes, "No framework was found. If the repository holds the finished site, set Output directory to the folder with index.html (. for the root) and leave the build command empty.")
		}
	}
	return d
}
