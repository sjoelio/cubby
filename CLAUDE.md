After changing any project files, rebuild the binary with `go build -o cubby .`.

## Feature workflow

Build and test every new feature in its own git worktree, not in the main checkout. When it is done, merge it into `main`.

1. From the main checkout, create the worktree: `git worktree add .worktrees/<name> -b <name> main`.
2. Make all changes inside `.worktrees/<name>`, and commit them on the `<name>` branch.
3. Test inside the worktree: `go build -o cubby . && go test ./...`. Do not merge while either fails.
4. From the main checkout, merge: `git merge --no-ff <name>`.
5. Rebuild the binary in the main checkout: `go build -o cubby .`.
6. Clean up: `git worktree remove .worktrees/<name> && git branch -d <name>`.
