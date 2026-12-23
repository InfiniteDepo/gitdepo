// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package misc

import (
	"net/http"

	git_model "forgejo.org/models/git"
	"forgejo.org/services/context"
)

// RulesFileSchema returns the JSON Schema of the rules file
func RulesFileSchema(ctx *context.APIContext) {
	// swagger:operation GET /rules-file/schema.json miscellaneous getRulesFileSchema
	// ---
	// summary: Get the JSON Schema of the rules file (.gitdepo/rules.yaml), for editors
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     description: "The JSON Schema"
	//     schema:
	//       type: object

	ctx.Resp.Header().Set("Content-Type", "application/schema+json")
	ctx.Resp.WriteHeader(http.StatusOK)
	_, _ = ctx.Resp.Write(git_model.RulesFileSchema)
}
