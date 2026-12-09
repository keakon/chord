# Chord docs site

Starlight (Astro) site that renders `docs/*.md` and `docs/*_CN.md` from the
repository root.

## Quick start

Use Node.js 22.12.0 or newer.

```bash
cd website
npm install
npm run dev      # http://localhost:4321/chord/
```

`npm run dev` (and `npm run build`) automatically run `npm run sync` first,
which converts the source markdown in `../docs/` into Starlight content:
English pages are written under `src/content/docs/`, and Chinese pages under
`src/content/docs/zh/`. The synced markdown output is gitignored — never edit
those files directly. Always edit the source under `../docs/` and let `sync`
regenerate the content collection.

The same step generates the root-served brand images (favicon, touch icon,
social card) from `../assets/logo/chord-wordmark.svg` into `public/`. That
directory is generated and gitignored too — the wordmark SVGs are the only
brand sources checked in, so never add a derived image to `../assets/logo/`.
The header wordmark is referenced straight out of `../assets/logo/` by
`astro.config.mjs`, so it does not need generating.

## Layout

```
website/
├── astro.config.mjs        # Starlight config (sidebar, locales, base URL, logo)
├── public/                 # GENERATED from chord-wordmark.svg — do not edit
├── scripts/
│   └── build-logo-assets.mjs  # regenerates public/ brand images from the wordmark
├── package.json
├── tsconfig.json
├── src/
│   ├── components/
│   │   ├── Hero.astro      # Hero override: landing hero from `landing` frontmatter
│   │   └── landing/        # Landing-page sections, terminal demo, benchmark, copy box
│   ├── content.config.ts   # Content collection; extends the schema with `landing`
│   ├── content/
│   │   └── docs/
│   │       ├── index.mdx       # Hand-written English landing page
│   │       ├── zh/
│   │       │   ├── index.mdx   # Hand-written Chinese landing page
│   │       │   └── *.md        # SYNCED Chinese docs — do not edit by hand
│   │       └── *.md            # SYNCED English docs — do not edit by hand
│   ├── data/
│   │   └── benchmark.ts    # Landing benchmark numbers (mirrors docs/performance*.md)
│   └── styles/
│       └── custom.css      # Theme tweaks and landing-page tokens
```

## Authoring

The dev command syncs source docs once at startup. After changing `docs/`, run `npm run sync` in another terminal under `website/`, or restart the dev server. Refreshing the browser alone does not copy source changes.

- For new or updated docs content: **edit `docs/*.md` and `docs/*_CN.md`** at
  the repo root. They remain readable on GitHub directly.
- For navigation changes (sidebar groups, labels): edit
  `astro.config.mjs`'s `sidebar:` block.
- For the landing pages: edit `src/content/docs/index.mdx` and
  `src/content/docs/zh/index.mdx` together and keep their sections in step.
  Hero copy and the install command live in each page's `hero` and
  `landing` frontmatter.
- The terminal demo's storyline is `src/components/landing/demo-script.ts`
  (both locales) and its player is `demo-player.ts`. It is an illustration of
  Chord's TUI: keep it to behaviour Chord actually has, and update it when the
  cards, tool names, or info-panel sections it imitates change.
- When the measured results in `docs/performance.md` / `docs/performance_CN.md`
  change, update `src/data/benchmark.ts` and the hero tagline to match.

## Build for production

```bash
npm run build           # writes static HTML to website/dist/
npm run preview         # serve the built site locally
```

The CI workflow at `.github/workflows/docs.yml` runs the same `build` step
and deploys `dist/` to GitHub Pages on every change to `docs/`, `website/`,
the docs sync/check scripts, or the README / CONTRIBUTING files.
