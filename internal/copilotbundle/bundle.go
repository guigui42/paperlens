// Package copilotbundle holds the Copilot runtime embedded by `go tool bundler`
// at image build time. Importing it registers the bundle; without generated
// files it is empty and COPILOT_CLI_PATH must point at a runtime package.
package copilotbundle
