//go:build !windows && (!cgo || (!linux && !darwin && !freebsd))

package pluginhost

const supportPluginValue = "0"
