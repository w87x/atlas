# Web archives

Atlas's `web_archive_search` discovers historical captures. Give it an `url` for Wayback, Arquivo.pt, or Common Crawl; use `query` for Arquivo.pt full-text search. Wayback also accepts `prefix`, and `from`/`to` bound capture dates. Results identify the archive, original URL, timestamp and archive link. Search snippets and captures are historical, not current evidence.

Use `web_fetch` with `archive_source` to retrieve the latest capture, `archive_date` for a nearby capture, or a specific 14-digit `archive_timestamp` from search. For Common Crawl, pass the result's collection as `archive_collection`. The output labels the original URL, archive URL, capture time and collection. Archive fetches never fall through to a current page as though it were a snapshot.

Common Crawl checks at most three recent indexes, or three closest to the requested date. Use `collection` in `web_archive_search` to target an index explicitly. Date selection is limited to the captures returned by those indexes; it is not a complete global history. The source stores WARC records rather than offering Wayback-style page replay, so the archive URL points to the relevant index query. Arquivo.pt date selection is bounded to the most recent 100 captures and reports when that bound prevents a reliable choice.

In automatic mode, unavailable or blocked live pages may fall back to Wayback, Arquivo.pt and then Common Crawl. Archived results are labelled and are never learned as a host-wide preference; later requests try the live page again. Archive requests are bounded and private addresses, URL credentials, and credential-like query parameters are not sent to public archives. Public archive services can be slow or unavailable and do not preserve every page.
