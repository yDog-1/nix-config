---
name: bootstrap-project
description: Set up a new repository with a Nix development shell, native package management, pre-commit checks, and AGENTS.md. Use when asked to bootstrap or scaffold a project, or to add this setup to an existing repository on request.
---

# Bootstrap a project

1. Inspect the target directory and its instructions. Preserve existing files and conventions. Add this setup to an existing repository only when asked. Ask for the language or project purpose if neither the request nor the repository gives you enough information to choose a starter.
2. Put the runtime, compiler, system libraries, and shared development tools in `flake.nix`. Provide `devShells.<system>.default` and hook checks for `x86_64-linux`, `aarch64-linux`, `x86_64-darwin`, and `aarch64-darwin`. Pin flake inputs in `flake.lock`. Use the ecosystem's standard package manager for project libraries and project-specific plugins. Keep its manifest and lockfile, where supported. Do not install the same tool or library through both systems.
3. Use `git-hooks.nix` to set up pre-commit when developers enter the Nix development shell. Use the project's own commands for formatting, linting, and fast tests. Make the fast test hook run once per commit without passing filenames. Keep slow or external-service tests out of pre-commit and document their separate command if present. Inspect existing Git hooks and `core.hooksPath` before entering a shell that can change them. Use a disposable clone to verify hook installation if it would replace existing hooks.
4. Add a minimal runnable example and a test that asserts its behavior. Run the formatter, linter, and tests. Verify the hook in a disposable Git repository by confirming that a failing check blocks a commit and that a clean commit succeeds. Run `nix flake check --all-systems --no-build` after making new files visible to the flake evaluator. Distinguish evaluation from runtime checks in the handoff.
5. Create or update the root `AGENTS.md` instead of generating a `README.md`. Record the actual setup, run, and check commands, the dependency split, and the agreed development policies. Include only policies confirmed by the user or already established in the repository.

## Follow up on undecided policies

Do not turn a recommendation into a repository rule. If a missing policy does not block setup, finish the scaffold and list the open decisions in a separate section of `AGENTS.md`. Give one concrete question per open decision, such as where integration tests should run or which checks should block a merge. Ask the most consequential open question in your handoff so the user can decide in the next exchange. Update `AGENTS.md` as policies are confirmed.
