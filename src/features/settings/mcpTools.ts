import type { Messages } from "../../locales";

/**
 * Maps an MCP tool identifier (e.g. `list_annotations`) to its localized
 * human-readable title, falling back to a title-cased phrase if an unknown
 * tool name is encountered.
 */
export function formatMcpToolLabel(toolName: string, m: Messages): string {
  switch (toolName) {
    case "add_feed_entry":
      return m.mcpTool_add_feed_entry();
    case "add_to_collection":
      return m.mcpTool_add_to_collection();
    case "apply_metadata_patch":
      return m.mcpTool_apply_metadata_patch();
    case "apply_tags":
      return m.mcpTool_apply_tags();
    case "cancel_job":
      return m.mcpTool_cancel_job();
    case "check_citations":
      return m.mcpTool_check_citations();
    case "create_note":
      return m.mcpTool_create_note();
    case "create_subscription":
      return m.mcpTool_create_subscription();
    case "delete_subscription":
      return m.mcpTool_delete_subscription();
    case "expand_graph":
      return m.mcpTool_expand_graph();
    case "export_citations":
      return m.mcpTool_export_citations();
    case "export_extraction":
      return m.mcpTool_export_extraction();
    case "export_pdf_annotations":
      return m.mcpTool_export_pdf_annotations();
    case "extract_paper":
      return m.mcpTool_extract_paper();
    case "find_graph_paths":
      return m.mcpTool_find_graph_paths();
    case "find_related":
      return m.mcpTool_find_related();
    case "format_citations":
      return m.mcpTool_format_citations();
    case "get_app_info":
      return m.mcpTool_get_app_info();
    case "get_comparison":
      return m.mcpTool_get_comparison();
    case "get_extraction":
      return m.mcpTool_get_extraction();
    case "get_graph":
      return m.mcpTool_get_graph();
    case "get_graph_context":
      return m.mcpTool_get_graph_context();
    case "get_job":
      return m.mcpTool_get_job();
    case "get_paper":
      return m.mcpTool_get_paper();
    case "get_paper_outline":
      return m.mcpTool_get_paper_outline();
    case "get_privacy":
      return m.mcpTool_get_privacy();
    case "get_subscription":
      return m.mcpTool_get_subscription();
    case "import_file":
      return m.mcpTool_import_file();
    case "import_identifier":
      return m.mcpTool_import_identifier();
    case "import_pdf_annotations":
      return m.mcpTool_import_pdf_annotations();
    case "import_zotero":
      return m.mcpTool_import_zotero();
    case "list_annotations":
      return m.mcpTool_list_annotations();
    case "list_citation_styles":
      return m.mcpTool_list_citation_styles();
    case "list_collections":
      return m.mcpTool_list_collections();
    case "list_discover_sources":
      return m.mcpTool_list_discover_sources();
    case "list_extraction_schemas":
      return m.mcpTool_list_extraction_schemas();
    case "list_feed":
      return m.mcpTool_list_feed();
    case "list_graph_neighbors":
      return m.mcpTool_list_graph_neighbors();
    case "list_jobs":
      return m.mcpTool_list_jobs();
    case "list_notes":
      return m.mcpTool_list_notes();
    case "list_papers":
      return m.mcpTool_list_papers();
    case "list_references":
      return m.mcpTool_list_references();
    case "list_scrape_sources":
      return m.mcpTool_list_scrape_sources();
    case "list_services":
      return m.mcpTool_list_services();
    case "list_subscriptions":
      return m.mcpTool_list_subscriptions();
    case "list_tags":
      return m.mcpTool_list_tags();
    case "probe_services":
      return m.mcpTool_probe_services();
    case "read_paper":
      return m.mcpTool_read_paper();
    case "rebuild_index":
      return m.mcpTool_rebuild_index();
    case "refresh_subscription":
      return m.mcpTool_refresh_subscription();
    case "regenerate_citation_key":
      return m.mcpTool_regenerate_citation_key();
    case "remove_from_collection":
      return m.mcpTool_remove_from_collection();
    case "render_paper_page":
      return m.mcpTool_render_paper_page();
    case "retry_job":
      return m.mcpTool_retry_job();
    case "run_scrape":
      return m.mcpTool_run_scrape();
    case "scrape_site":
      return m.mcpTool_scrape_site();
    case "search_discover":
      return m.mcpTool_search_discover();
    case "search_in_paper":
      return m.mcpTool_search_in_paper();
    case "search_papers":
      return m.mcpTool_search_papers();
    case "search_scrape_metadata":
      return m.mcpTool_search_scrape_metadata();
    case "update_feed":
      return m.mcpTool_update_feed();
    case "update_subscription":
      return m.mcpTool_update_subscription();
    case "wait_job":
      return m.mcpTool_wait_job();
    default:
      return toolName
        .split("_")
        .filter(Boolean)
        .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
        .join(" ");
  }
}
