// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

import (
	api "forgejo.org/modules/structs"
)

// codeScanningParameterBodies is not a response: it includes the code scanning options in the definitions
// swagger:response codeScanningParameterBodies
type swaggerCodeScanningParameterBodies struct {
	// in:body
	UploadCodeScanningSarifOption api.UploadCodeScanningSarifOption
	// in:body
	EditCodeScanningAlertOption api.EditCodeScanningAlertOption
}

// CodeScanningSarifsReceipt
// swagger:response CodeScanningSarifsReceipt
type swaggerResponseCodeScanningSarifsReceipt struct {
	// in:body
	Body api.CodeScanningSarifsReceipt `json:"body"`
}

// CodeScanningAlertList
// swagger:response CodeScanningAlertList
type swaggerResponseCodeScanningAlertList struct {
	// in:body
	Body []api.CodeScanningAlert `json:"body"`

	// The total number of alerts that match
	TotalCount int64 `json:"X-Total-Count"`
}

// CodeScanningAlert
// swagger:response CodeScanningAlert
type swaggerResponseCodeScanningAlert struct {
	// in:body
	Body api.CodeScanningAlert `json:"body"`
}
