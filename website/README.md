# flyer-base.com website

The project website: a landing page, the sponsors page and the docs. Built with
[Hugo](https://gohugo.io) and the [Docsy](https://www.docsy.dev) theme, and
checked by [`.github/workflows/website.yml`](../.github/workflows/website.yml).
Production runs on Knative Serving at `https://flyer-base.com/`; GitHub Pages is
an optional preview.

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
| `layouts/migrate/list.html`, `data/migrate.yaml`, `assets/js/fb-migrate.js` | The interactive Firebase migration page at `/migrate/`. The long form is `docs/migrating-from-firebase.md` |
| `layouts/contribute/list.html`, `data/contribute.yaml`, `static/images/contribute/` | How contributions work, at `/contribute/`, with screenshots of the live board. Take them again when its pages change |
| `layouts/start/list.html`, `data/start.yaml`, `static/images/start/` | The one prompt to try Flyerbase, at `/start/`. The steps a coding tool follows are in `examples/start/GUIDE.md` |
| `content/docs/` | Getting started, the docs index, and the adapter for `docs/` |
| `assets/scss/` | Brand colours and landing styles |

## Domain

`baseURL` in `hugo.yaml` is `https://flyer-base.com/`. The GitHub Pages preview
overrides it with the Pages address, so it works before and after DNS is set up.
To turn the preview on, set Settings > Pages > Source to GitHub Actions.
