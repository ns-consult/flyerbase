# flyerbase.io website

The project website: a landing page, the sponsors page and the docs. Built with
[Hugo](https://gohugo.io) and the [Docsy](https://www.docsy.dev) theme, and
deployed to GitHub Pages by [`.github/workflows/website.yml`](../.github/workflows/website.yml).

The docs pages are not copied here. The content adapter in
`content/docs/_content.gotmpl` reads every Markdown file in the repository's
[`docs/`](../docs) folder, so a docs change on `main` is a website change too.
Relative links between docs become site links; links to code go to GitHub.

## Run it locally

You need Hugo extended 0.172 or newer, Dart Sass 1.106 (`brew install
sass/sass/sass`), Go and Node 22. Then, from the repository root:

```sh
make site-serve   # http://localhost:1313
make site         # build into website/public
```

## Where things live

| Path | What |
|---|---|
| `hugo.yaml` | Site config, menu, and the top sponsor (`params.top_sponsor`) |
| `layouts/home.html` | The landing page |
| `data/home.yaml` | Landing page features, CNCF stack and roadmap |
| `layouts/sponsors/list.html` | The sponsors page |
| `content/docs/` | Getting started, the docs index, and the adapter for `docs/` |
| `assets/scss/` | Brand colours and landing styles |

## Domain

The site is built for `flyerbase.io`. CI takes the base URL from GitHub Pages,
so until the domain is set up the site serves from the default Pages address.
To use the domain, point its DNS at GitHub Pages and set it under Settings >
Pages > Custom domain.
