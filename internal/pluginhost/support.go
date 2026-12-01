package pluginhost

const SupportPluginHeader = "X-CPA-SUPPORT-PLUGIN"

// SupportPluginHeaderValue reports whether the current binary has a native plugin loader.
func SupportPluginHeaderValue() string {
	return supportPluginValue
}
