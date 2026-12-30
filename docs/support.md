# Who maintains Flyerbase, and how to get help

Read this before you run something on Flyerbase that has to stay up.

## Who decides

**One person maintains Flyerbase:** [Nick Stoddart](https://nickstoddart.com),
[@nick-transition](https://github.com/nick-transition) on GitHub. Only they can

- put a change on `main`,
- approve what the [swarm of agents](../CONTRIBUTING.md) made, and
- publish a [release](releasing.md).

Agents write most of the code, and some of them merge under rules that the maintainer
set. They act on the maintainer's behalf and publish no release. More maintainers are meant to
join, and this page will name them.

**If the maintainer is away, nobody else can merge or release.** There is no deputy.
What you have already goes on working: an install asks nothing of us while it runs.
And you can make what you need yourself, since everything is here under the
[Apache License 2.0](../LICENSE):

```sh
git checkout v0.1.0                       # the release that you run, or a commit of main
git cherry-pick <the fix>
export IMAGES=registry.example.com/flyerbase PUSH=1
hack/release.sh images v0.1.1-acme.1 out/ # your images, amd64 and arm64
hack/release.sh files v0.1.1-acme.1 out/  # the chart that names them, and the CLI
```

If you plan to depend on Flyerbase, try this once before you need it.

## Where to ask

| What | Where |
| --- | --- |
| A question | An [issue](https://github.com/ns-consult/flyerbase/issues/new/choose), a blank one. Discussions are off, so that there is one place to look |
| A bug | A [bug report](https://github.com/ns-consult/flyerbase/issues/new?template=bug.yml). Say if it stops you from running, or loses or shows data |
| A wish | A [feature request](https://github.com/ns-consult/flyerbase/issues/new?template=feature.yml) |
| A security problem | Privately, as [SECURITY.md](../SECURITY.md) says. Never in an issue |

## What to expect

We do our best and promise no times. This is the order in which we take things:

| What it does | What happens |
| --- | --- |
| **Critical:** loses data, shows it to the wrong person, or stops an install without a way around | Goes before all other work. The fix comes as a patch release of the [latest release](compatibility.md#which-releases-get-fixes), without the rest of `main` |
| **Major:** something documented doesn't work, and there is a way around | Is fixed on `main` ahead of new features, and comes with the next release |
| **Minor:** all else | Is fixed when it fits, perhaps never. The issue says so if we decide against it |

Nobody is on call, at night or in the day. If you need a promised time, you need somebody
of your own who can build Flyerbase and fix it, or a contract with somebody who can.

**Paid support:** there is no support plan for Flyerbase to buy today. The consulting that the
[README](../README.md#about) mentions is a separate offer for a company's own projects. To
find out if it can cover an install, ask at [nickstoddart.com](https://nickstoddart.com).

## A fix from outside

You don't have to be a member to get a critical bug fixed. If you have the fix:

1. [Report the bug](https://github.com/ns-consult/flyerbase/issues/new?template=bug.yml),
   with the steps that show it. For a security problem write to us
   [privately](../SECURITY.md) and put the fix there.
2. Open a pull request for it that names the issue, with a test that fails without the
   fix. Sign off your commits. This is the exception to
   [working through the board](../CONTRIBUTING.md): it is for critical bugs only.
3. The maintainer reads it, runs the checks and merges it. If something is missing, we
   finish it with your name kept on the commit.
4. It goes out as a patch release.

We promise no time for this either. Steps 3 and 4 take the checks of the pull request and
those of the release, up to an hour each, once the maintainer is at it. Until then, run
your own build as above.
