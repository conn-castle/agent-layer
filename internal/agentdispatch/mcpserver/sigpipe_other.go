//go:build !unix

package mcpserver

func suppressMCPSIGPIPE() func() { return func() {} }
