# Agent Guidelines for `salat-break`

## Release & Changelog Convention

Whenever cutting and publishing a new release (`vX.Y.Z`):

1. **Create an annotated incremental tag** on `main` (e.g. `v0.4.2`) and push it to `origin`:
   ```bash
   git tag -a vX.Y.Z -m "Release vX.Y.Z"
   git push origin vX.Y.Z
   ```
   Pushing the `v*` tag triggers `.github/workflows/release.yml`, which builds the static binaries (`linux-amd64`, `darwin-amd64`, `darwin-arm64`) and creates the GitHub Release.

2. **Publish a formatted changelog on the GitHub Release using `gh` CLI** (`gh release edit`) so the release title and body match the established release format:
   ```bash
   gh release edit vX.Y.Z --title "Release vX.Y.Z" --notes-file /tmp/release-vX.Y.Z.md
   ```

3. **Required Release Notes Template**:
   - **Title**: `Release vX.Y.Z`
   - **Body**:
     ```markdown
     Release vX.Y.Z

     <1-2 sentence high-level summary highlighting the main user-facing improvements in **bold**.>

     ### ✨ What's Changed (since `vPREV`)

     - **<emoji> <Feature or Fix Title>** (`<short-sha>`):
       - <Concise bullet describing the change and its impact.>
       - <Additional detail if needed.>

     - **🧪 Tests & Documentation** (`<short-sha>`):
       - <Summary of added/updated tests and docs.>

     **Full Changelog**: https://github.com/Oussama-El-Amrani/salat-break/compare/vPREV...vX.Y.Z
     ```
   - Always verify the published release with `gh release view vX.Y.Z --json name,url,body` and remove any temporary notes file afterward.
