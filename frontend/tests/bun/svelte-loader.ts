// Svelte compilation for `bun test`, the counterpart of `@sveltejs/vite-plugin-svelte` in the vitest
// lane. Bun has no framework support of its own — its docs list browser mode as unsupported — so this
// is the one piece of the lane the runner cannot do for itself.
//
// Two shapes need it. A `.svelte` file goes to `compile()` with the client target, because
// @testing-library/svelte mounts a component rather than rendering a string. A `.svelte.ts` file holds
// runes, and runes are compiled: `compileModule` is the public entry, and it parses JavaScript, so the
// TypeScript comes off first — which is what the Vite plugin does behind its back before the same call.

import { compile, compileModule } from 'svelte/compiler';

const typescript = new Bun.Transpiler({ loader: 'ts' });

/** The runes a file can only have meaning if something compiled them. */
const RUNES = /\$(state|derived|effect|props|bindable|inspect)\b/;

Bun.plugin({
    name: 'mike-svelte-loader',
    loader: { '.svelte': 'js' },
    // @testing-library/svelte-core ships `props.svelte.js`, whose `$state` needs this transform too,
    // and Bun withholds node_modules from a plugin unless the plugin asks for them.
    nodeModules: true,
    setup(build) {
        build.onLoad({ filter: /\.svelte\.[jt]s$/ }, async (args) => {
            const source = await Bun.file(args.path).text();
            if (!RUNES.test(source)) {
                // No runes to compile: hand the file back to Bun's own handling. Returning nothing
                // would leave Bun with a declared loader and no contents for it.
                return { contents: source, loader: args.path.endsWith('.js') ? 'js' : 'ts' };
            }
            try {
                const javascript = args.path.endsWith('.ts') ? await typescript.transform(source) : source;
                const { js } = compileModule(javascript, { filename: args.path });
                return { contents: js.code, loader: 'js' };
            } catch (err: any) {
                return { errors: [{ text: `${args.path}: ${err.message}` }] };
            }
        });

        build.onLoad({ filter: /\.svelte$/ }, async (args) => {
            const source = await Bun.file(args.path).text();
            try {
                const { js } = compile(source, { generate: 'client', filename: args.path });
                return { contents: js.code, loader: 'js' };
            } catch (err: any) {
                return { errors: [{ text: `${args.path}: ${err.message}` }] };
            }
        });
    },
});
