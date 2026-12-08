package snclient

func init() {
	RegisterModule(
		&AvailableListeners,
		"NodeExporterServer",
		"/settings/NodeExporter/server",
		NewHandlerNodeExporter,
		ConfigInit{
			TypedConfigData{
				"agent path":    strDef("/usr/lib/snclient/node_exporter"),
				"agent args":    strDef(""),
				"agent address": strDef("127.0.0.1:9990"),
				"agent user":    strDef("nobody"),
				"url prefix":    strDef("/node"),
			},
			defaultManagedExporterConfig,
			"/settings/default",
			DefaultListenHTTPConfig,
		},
	)
}

func NewHandlerNodeExporter() Module {
	mod := &HandlerManagedExporter{
		name:           "nodeexporter",
		agentExtraArgs: "--web.listen-address=${agent address}",
	}

	return mod
}
