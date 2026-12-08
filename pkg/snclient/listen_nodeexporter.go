package snclient

func init() {
	RegisterModule(
		&AvailableListeners,
		"NodeExporterServer",
		"/settings/NodeExporter/server",
		NewHandlerNodeExporter,
		ConfigInit{
			TypedConfigData{
				"agent path":    TypedKey{"/usr/lib/snclient/node_exporter", TypeString},
				"agent args":    TypedKey{"", TypeString},
				"agent address": TypedKey{"127.0.0.1:9990", TypeString},
				"agent user":    TypedKey{"nobody", TypeString},
				"url prefix":    TypedKey{"/node", TypeString},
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
