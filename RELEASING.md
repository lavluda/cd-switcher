# Releasing CD-Switcher

Steps for maintainers. The [code signing policy](README.md#code-signing-policy) is in the README.

## macOS release

The macOS build runs on the maintainer's Mac, not in GitHub Actions, so the
Developer ID key never leaves that machine. Pushing a `vX.Y.Z` tag builds
Linux and Windows in CI; then run:

```sh
scripts/release-macos.sh vX.Y.Z              # add --no-upload to only build dist/
```

It builds the tagged commit in a temporary worktree, signs and notarizes a
universal `.dmg`, uploads it to the release and updates the
`lavluda/homebrew-tap` cask. Credentials are read from `~/.dbhome/apple.env`
(override with `CDS_APPLE_ENV_FILE`): `APPLE_SIGNING_IDENTITY`, `APPLE_ID`,
`APPLE_PASSWORD` (app-specific password) and `APPLE_TEAM_ID`.

## Windows release setup

1. Apply to [SignPath Foundation](https://signpath.org/). After approval, link
   the GitHub.com trusted build system to the SignPath project and set
   [`signpath-windows.xml`](.github/signpath-windows.xml) as its default artifact
   configuration. Use a production policy that requires manual approval.
2. In GitHub Actions settings, add the submitter token as the
   `SIGNPATH_API_TOKEN` secret. Set `SIGNPATH_ORGANIZATION_ID`,
   `SIGNPATH_PROJECT_SLUG`, and `SIGNPATH_SIGNING_POLICY_SLUG` as repository
   variables.
3. Run a release and approve the request in SignPath within two hours. GitHub
   publishes the Windows executable after verifying its timestamped signature.
   Link to the [code signing policy](README.md#code-signing-policy) from the release notes.
