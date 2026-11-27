// Package deploy holds the Docker setup for the services AI Hub can use
// (Apache Tika, SearXNG). It is embedded, so Settings can start them
// wherever AI Hub was installed, without the source folder.
package deploy

import "embed"

// Files are docker-compose.yml and searxng/settings.yml.
//
//go:embed docker-compose.yml searxng/settings.yml
var Files embed.FS
