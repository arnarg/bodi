`openapi.json` is norish's published API spec, copied from
`apps/docs/docs/reference/openapi.json` at tag `v0.26.1-beta`
(https://github.com/norish-recipes/norish). `spec_test.go` checks that every
path and response field the hand-written client relies on still exists.
Replace it when upgrading norish.
