// Every docs page as Markdown at /<slug>.md (the home page at /index.md), for people and LLMs.
import type { APIRoute, GetStaticPaths } from 'astro';
import { getCollection, type CollectionEntry } from 'astro:content';
// shortcut: reuses starlight-llms-txt's HTML→Markdown pipeline (renders MDX components, then simplifies),
// imported by path because the package exports only its plugin; if an upgrade moves the file the build
// fails here, then copy the function into this repo.
import { entryToSimpleMarkdown } from '../../node_modules/starlight-llms-txt/entryToSimpleMarkdown.ts';

export const getStaticPaths = (async () => {
	const docs = await getCollection('docs', (d) => !d.data.draft);
	return docs.map((entry) => ({ params: { slug: entry.id === 'index' || entry.id === '' ? 'index' : entry.id }, props: { entry } }));
}) satisfies GetStaticPaths;

export const GET: APIRoute<{ entry: CollectionEntry<'docs'> }> = async (context) => {
	const { entry } = context.props;
	const body = await entryToSimpleMarkdown(entry, context);
	const head = entry.data.description ? `# ${entry.data.title}\n\n> ${entry.data.description}\n\n` : `# ${entry.data.title}\n\n`;
	return new Response(head + body + '\n', { headers: { 'Content-Type': 'text/markdown; charset=utf-8' } });
};
