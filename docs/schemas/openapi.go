package schemas

import _ "embed"

// DataAPI is the OpenAPI 3.1 document of the Data API
// (openapi/data-api.openapi.json). internal/openapi checks test traffic
// against it.
//
//go:embed openapi/data-api.openapi.json
var DataAPI []byte
