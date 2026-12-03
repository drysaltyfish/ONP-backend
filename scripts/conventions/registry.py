"""The convention checks, in the order they run.

Adding a convention: add scripts/conventions/checks/<name>.py exposing
`run(ctx)` and `NAMES`, then add it to this tuple. The runner refuses two
checks that claim the same name, so a copied file cannot silently replace the
check it was copied from (retro 2026-12-02-refactor-07 section 11.3: a new
convention is a new file, not an edit to a shared 489-line script).
"""
from .checks import (
    db_one_single_row,
    docs_links,
    docs_required,
    errs_internal,
    file_length,
    no_ad_hoc_decoders,
    no_audit_helpers,
    no_bare_handlers,
    no_direct_defaults,
    no_duplicated_db_helpers,
    no_legacy_pagination,
    no_page_literals,
    no_response_wrappers,
    no_service_fail,
    no_service_mount,
    pagination_shapes,
    path_param_helper,
    readme_length,
    readme_sections,
    rejection_code_origin,
    single_construction_site,
    single_cursor_codec,
    single_db_querier,
    test_auth_adapter,
    tx_rollback_owner,
)

# The order below is the order the gate prints its report in; keep it stable so
# a diff of two runs only shows changed outcomes.
CHECKS = (
    docs_required,
    readme_length,
    readme_sections,
    docs_links,
    file_length,
    no_service_fail,
    no_ad_hoc_decoders,
    no_legacy_pagination,
    no_response_wrappers,
    pagination_shapes,
    no_duplicated_db_helpers,
    no_service_mount,
    no_audit_helpers,
    no_direct_defaults,
    path_param_helper,
    single_db_querier,
    single_cursor_codec,
    no_bare_handlers,
    no_page_literals,
    tx_rollback_owner,
    single_construction_site,
    test_auth_adapter,
    errs_internal,
    db_one_single_row,
    rejection_code_origin,
)
