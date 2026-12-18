package engine

import (
	"errors"

	"github.com/jumpserver/koko/pkg/chen/sqlservice"
)

func catalogProgramFailure(err error) (int, APIError) {
	switch {
	case errors.Is(err, sqlservice.ErrCatalogUnsupported):
		return 422, APIError{"catalog_operation_unsupported", "This operation is not currently supported for the connected database version."}
	case errors.Is(err, errRoutineCatalogChanged):
		return 409, APIError{"catalog_contract_changed", "Catalog version changed; refresh the object list"}
	case errors.Is(err, sqlservice.ErrObjectChanged):
		return 409, APIError{"catalog_object_changed", "Object definition changed; read it again"}
	default:
		return 0, APIError{}
	}
}

func (req *catalogRequest) describeProgramCatalog() {
	scope := req.scope
	switch scope.operation {
	case "capabilities":
		req.describeCatalog("Read catalog capabilities", "collections")
	case "objects":
		if scope.collection != "" {
			label := scope.kind
			if label == "" {
				label = scope.collection
			}
			req.describeCatalog("List objects ("+label+")", "objects")
		}
	case "object-detail":
		req.describeCatalog("Inspect object", "", scope.ref.Name)
	case "object-definition":
		req.describeCatalog("View DDL definition", "", scope.ref.Name)
	case "object-recovery":
		req.describeCatalog("View recovery definition", "", scope.ref.Table, scope.ref.Name)
	}
}

func (req *catalogRequest) definitionOutcome(status string) {
	req.outcome = status
	switch status {
	case "truncated":
		req.replay.Detail = "Partial definition"
	case "command_warning_confirmation_required":
		req.replay.Kind = "warning"
		req.replay.Detail = "Reading the definition requires confirmation"
	case "command_review_required":
		req.replay.Failure = "Reading the definition requires approval"
	case "restricted", "command_rejected_by_acl":
		req.replay.Failure = "Access to the definition was denied"
	case "unsupported":
		req.replay.Failure = "Definition unavailable for this object"
	}
}
