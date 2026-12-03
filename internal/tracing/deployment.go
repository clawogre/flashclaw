package tracing

import (
	"strings"

	"go.opentelemetry.io/otel/attribute"
)

func deploymentAttributes(buildVersion, hostname string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String("langfuse.environment", normalizeEnvironment(hostname))}
	if buildVersion != "" {
		attrs = append(attrs, attribute.String("langfuse.release", buildVersion))
	}
	return attrs
}

func normalizeEnvironment(hostname string) string {
	const maxLength = 40
	if hostname == "" {
		return "unknown"
	}
	name := strings.Map(func(r rune) rune {
		switch {
		case 'A' <= r && r <= 'Z':
			return r + ('a' - 'A')
		case 'a' <= r && r <= 'z', '0' <= r && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, hostname)
	if strings.HasPrefix(name, "langfuse") {
		name = "host-" + name
	}
	return name[:min(len(name), maxLength)]
}
