# Contributing to Thyra

Thanks for taking an interest in Thyra! Bug reports, questions, and pull requests are all welcome, and so are
fixes for things that are hard to understand in the documentation.

## Reporting a problem

[Create an issue](https://github.com/vehagn/thyra/issues/new/choose) with what you did, what you expected, and
what happened instead. The output of `thyra version` is a great help, as well as what kind of machines you have.

Take a look at what you paste before you send it. Never include anything from the `.thyra/` folder, since that's
where the keys to your cluster are.

If you've found a way to get hold of someone's keys or machines, please follow the [security policy](SECURITY.md)
instead.

## Suggesting a change

If it's a small fix, go ahead and create a pull request. For anything bigger, create an issue first, so that we
can agree on what it should do before you spend time on it.

Thyra is a tool for setting up a cluster and looking after its machines, and we'd like to keep it small. What runs
*in* the cluster is mostly left to others. If you're missing something there, a
[module](docs/developing.md#adding-a-module) is often the best fit.

## Getting started

You need [Go](https://go.dev) and [just](https://just.systems), or a container engine if you'd rather use the
[development container](docs/developing.md#the-repository). The repository uses SHA-256 for its commits, so you
also need `git` 2.29 or newer.

Start by cloning the repository

```sh
git clone git@github.com:vehagn/thyra.git
cd thyra
```

and check that everything works by running

```sh
just thyra test
```

You can then build and install your own version of Thyra with

```sh
just thyra install
```

You don't need any spare machines to work on Thyra. The tests use made-up ones, and there's a
[test lab](docs/developing.md#test-lab) with virtual machines for when you want to see a change in action.

[Working on Thyra](docs/developing.md) explains where to find things in the code, and how to add a module or a
command.

## Before you send it

Make sure that these pass

```sh
just thyra test
just thyra lint
just thyra check
```

If you've changed what Thyra does, add a test for it, and update the documentation in `docs/` as well.

What Thyra prints is read by people who may be setting up their first cluster. Keep it short, use plain words, and
tell them what to do next if something goes wrong. We use British spelling.

The first line of a commit follows [Conventional Commits](https://www.conventionalcommits.org), e.g.
`fix(sync): wait for the node to be ready`. The release notes are made from these lines, so write them for
someone who uses Thyra. Start with `feat` for something new, `fix` for a bug, or e.g. `docs`, `test`, or
`refactor` for the rest. Add a `!` in front of the colon if people have to change something when they upgrade.

CI runs the same checks on the pull request, and also sets up clusters on virtual machines if you've changed the
code. This takes about a quarter of an hour, so there's no need to wait for it.

## Licence

Thyra is licensed under the [Apache License, Version 2.0](LICENSE), and so is everything you contribute to it.
