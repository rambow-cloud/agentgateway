-- Both UI backends pass the verified issuer and subject separately from filters.
-- Never expose this function directly to end users.
CREATE OR REPLACE FUNCTION agw_directory_session_page(
    store name, issuer_id text, actor text, collection text, org text,
    item text, search text, page_size integer, start_at integer, token_iat bigint
) RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path FROM CURRENT AS $$
WITH RECURSIVE active AS (
    SELECT h.document FROM agw_directory_current c
    JOIN agw_directory_history h USING (uid,revision)
    JOIN agw_directory_users u ON u.id=actor AND NOT u.suspended
    WHERE c.issuer=issuer_id AND store=current_schema()
      AND (NOT COALESCE((h.document->'revokedThrough') ? actor,false)
           OR token_iat BETWEEN (h.document->'revokedThrough'->>actor)::bigint + 1
                            AND floor(extract(epoch FROM statement_timestamp()))::bigint)
), mine AS (
    SELECT m.organization, m.admin FROM agw_directory_members m, active WHERE m.subject=actor
      AND (org='' OR m.organization=org)
), teams AS (
    SELECT g FROM active, jsonb_array_elements(document->'groups') g
    JOIN mine ON mine.organization=g->>'organization'
    WHERE collection='workspaces'
), inherited(g) AS (
    SELECT g FROM teams WHERE g->'members' ? actor
    UNION
    SELECT t.g FROM inherited i JOIN teams t
      ON t.g->>'organization'=i.g->>'organization' AND t.g->>'id'=i.g->>'parent'
      AND t.g->>'kind'='department'
), spaces AS (
    SELECT organization,workspace FROM agw_directory_bindings WHERE subject=actor
      AND (expires_at IS NULL OR expires_at > extract(epoch FROM now()))
    UNION
    SELECT g->>'organization', grant_doc->>'workspace'
    FROM inherited, active, jsonb_array_elements(g->'grants') grant_doc
    WHERE NOT EXISTS (SELECT FROM jsonb_array_elements(document->'exclusions') x
        WHERE x->>'user'=actor AND x->>'organization'=g->>'organization'
          AND x->>'workspace'=grant_doc->>'workspace')
), visible AS (
    SELECT o.id, o.name, o.id organization, jsonb_build_object('admin',m.admin) details
    FROM mine m JOIN agw_directory_organizations o ON o.id=m.organization
    WHERE collection='organizations'
    UNION ALL
    SELECT w.id,w.name,w.organization,'{}'::jsonb
    FROM mine m JOIN agw_directory_workspaces w USING (organization)
    WHERE collection='workspaces' AND (m.admin OR (w.organization,w.id) IN (SELECT * FROM spaces))
    UNION ALL
    SELECT u.id,u.name,m.organization,jsonb_build_object('admin',m.admin,'suspended',u.suspended)
    FROM mine a JOIN agw_directory_members m USING (organization)
    JOIN agw_directory_users u ON u.id=m.subject
    WHERE collection='members' AND (a.admin OR u.id=actor)
), matched AS (
    SELECT * FROM visible WHERE (item='' OR id=item)
      AND (strpos(lower(name),lower(search))>0 OR strpos(lower(id),lower(search))>0)
), page AS (
    SELECT * FROM matched ORDER BY lower(name),organization,id LIMIT page_size OFFSET start_at
)
SELECT CASE WHEN EXISTS (SELECT FROM active) THEN jsonb_build_object(
    'total',(SELECT count(*) FROM matched),
    'items',coalesce((SELECT jsonb_agg(jsonb_build_object('id',id,'name',name,'organization',organization)
        || details ORDER BY lower(name),organization,id) FROM page),'[]'::jsonb)) END;
$$;
REVOKE EXECUTE ON FUNCTION agw_directory_session_page FROM PUBLIC;

-- Readers that cannot pass a verified iat fail closed after a suspension.
CREATE OR REPLACE FUNCTION agw_directory_page(
    store name, issuer_id text, actor text, collection text, org text,
    item text, search text, page_size integer, start_at integer
) RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path FROM CURRENT AS $$
SELECT agw_directory_session_page($1,$2,$3,$4,$5,$6,$7,$8,$9,NULL);
$$;
REVOKE EXECUTE ON FUNCTION agw_directory_page FROM PUBLIC;
