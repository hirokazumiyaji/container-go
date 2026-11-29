//go:build integration

package examples

import "github.com/hirokazumiyaji/container-go/internal/integrationtest"

// Public ECR mirrors of Docker Hub library images. Alias the shared refs so
// examples stay on the same images CI caches for the Docker integration job.
const (
	integrationRedis  = integrationtest.RedisImage
	integrationNginx  = integrationtest.NginxImage
	integrationAlpine = integrationtest.AlpineImage
)
