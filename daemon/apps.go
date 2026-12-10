package daemon

import "slices"

// MCP Apps (io.modelcontextprotocol/ui): tools point at ui:// resources
// that hosts render, and the rendered app calls tools back through the
// host by the server's own names. The hub declares the extension to every
// server, so they offer their UI; passes tools' _meta through untouched;
// routes a tool's ui:// resource to its server; accepts an app's call by
// the tool's own name; and keeps app-only tools from clients that don't
// render apps, which would otherwise show them to the model.

const (
	AppsExtension = "io.modelcontextprotocol/ui"
	AppsMimeType  = "text/html;profile=mcp-app"
)

// appsCapability is what the hub tells servers it supports.
func appsCapability() map[string]any {
	return map[string]any{"mimeTypes": []any{AppsMimeType}}
}

// clientRendersApps: the client declared MCP Apps with the HTML type.
func clientRendersApps(caps map[string]any) bool {
	ext, _ := caps["extensions"].(map[string]any)
	ui, _ := ext[AppsExtension].(map[string]any)
	types, _ := ui["mimeTypes"].([]any)
	return slices.Contains(types, any(AppsMimeType))
}

// toolUI is a tool's ui:// resource, from _meta.ui.resourceUri or the
// deprecated flat _meta["ui/resourceUri"].
func toolUI(def map[string]any) string {
	meta, _ := def["_meta"].(map[string]any)
	if ui, ok := meta["ui"].(map[string]any); ok {
		if u, ok := ui["resourceUri"].(string); ok {
			return u
		}
	}
	u, _ := meta["ui/resourceUri"].(string)
	return u
}

// visibleTo: whether the tool's visibility includes who ("model" or
// "app"); both when it says nothing.
func visibleTo(def map[string]any, who string) bool {
	meta, _ := def["_meta"].(map[string]any)
	ui, _ := meta["ui"].(map[string]any)
	vis, ok := ui["visibility"].([]any)
	if !ok {
		return true
	}
	return slices.Contains(vis, any(who))
}

// declaresApps: the server declared the extension itself.
func declaresApps(caps map[string]any) bool {
	ext, _ := caps["extensions"].(map[string]any)
	_, ok := ext[AppsExtension]
	return ok
}
