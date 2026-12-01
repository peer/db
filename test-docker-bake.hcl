variable "PEERDB_IMAGE" {
  default = "peerdb-image"
}

variable "PLAYWRIGHT_IMAGE" {
  default = "peerdb-playwright-image"
}

group "default" {
  targets = ["peerdb", "playwright"]
}

target "peerdb" {
  context    = "."
  dockerfile = "Dockerfile"
  target     = "production"
  args = {
    PEERDB_BUILD_FLAGS = "-cover -race -covermode atomic"
    # Go implements encoding/json with its JSON v2 implementation by default, which reads a global lookup table for every byte of every JSON
    # string it decodes. The race detector records every such read in shadow memory which all threads reading the table contend on, so in a
    # binary built with the race detector concurrent decoding of ElasticSearch responses is several times slower than with the JSON v1
    # implementation, enough for searches of filters to run past the timeouts of the tests. Builds without the race detector are not affected.
    # TODO: Remove GOEXPERIMENT once Go decodes JSON strings without reading a global lookup table.
    #       See: https://github.com/golang/go/issues/83544
    GOEXPERIMENT       = "nojsonv2"
    VITE_COVERAGE      = "true"
    VITE_E2E_TESTS     = "true"
  }
  tags = ["${PEERDB_IMAGE}"]
}

target "playwright" {
  context    = "."
  dockerfile = "playwright.dockerfile"
  tags       = ["${PLAYWRIGHT_IMAGE}"]
}
