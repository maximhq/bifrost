package gnani

import (
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// Gnani returns detail.message for validation and quota errors, and error.message for upstream failures.
func speechAPIError(resp *fasthttp.Response) *schemas.BifrostError {
	var fields struct {
		Detail struct {
			Message string `json:"message"`
			Code    string `json:"error_code"`
		} `json:"detail"`
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	err := providerUtils.HandleProviderAPIError(resp, &fields)
	if fields.Detail.Message != "" {
		err.Error.Message = fields.Detail.Message
		err.Error.Code = new(fields.Detail.Code)
	} else if fields.Error.Message != "" {
		err.Error.Message = fields.Error.Message
		err.Error.Type = new(fields.Error.Type)
	}
	return err
}
