-- A profile never grants access. The existing issuer and user id are authoritative.
CREATE TABLE IF NOT EXISTS agw_directory_profiles (
    directory_uid uuid NOT NULL,
    issuer text NOT NULL,
    subject text NOT NULL,
    external_id text NOT NULL,
    username text NOT NULL,
    email text,
    version bigint NOT NULL DEFAULT 1,
    directory_revision bigint NOT NULL,
    confirmed_by text NOT NULL DEFAULT session_user,
    confirmed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (issuer, subject),
    UNIQUE (issuer, external_id),
    FOREIGN KEY (directory_uid, directory_revision) REFERENCES agw_directory_history
);
REVOKE ALL ON agw_directory_profiles FROM PUBLIC;

-- Only a trusted provisioning operator may inspect or confirm profiles. A reviewed
-- preview binds the input, existing profile version and source directory revision.
CREATE OR REPLACE FUNCTION agw_directory_profile(store text, identity_data jsonb, confirmed jsonb DEFAULT NULL)
RETURNS jsonb LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    directory agw_directory_current%ROWTYPE;
    prior agw_directory_profiles%ROWTYPE;
    person agw_directory_users%ROWTYPE;
    preview jsonb;
BEGIN
    IF store IS DISTINCT FROM current_schema() OR jsonb_typeof(identity_data) IS DISTINCT FROM 'object'
       OR NOT identity_data ?& ARRAY['issuer','subject','externalId','userName'] THEN
        RAISE EXCEPTION 'Expected issuer, subject, externalId and userName';
    END IF;
    IF EXISTS (SELECT FROM jsonb_each(identity_data)
        WHERE key NOT IN ('issuer','subject','externalId','userName','email')
           OR jsonb_typeof(value)<>'string' OR octet_length(value#>>'{}') NOT BETWEEN 1 AND 256
           OR (value#>>'{}') ~ '(^[[:space:]]|[[:space:]]$|[[:cntrl:]])') THEN
        RAISE EXCEPTION 'Invalid profile field';
    END IF;
    -- Serialize confirmations with each other and directory replacement.
    SELECT * INTO directory FROM agw_directory_current WHERE issuer=identity_data->>'issuer' FOR UPDATE;
    SELECT * INTO person FROM agw_directory_users WHERE id=identity_data->>'subject';
    IF directory.uid IS NULL OR person.id IS NULL THEN
        RAISE EXCEPTION 'No existing directory user with this issuer and subject';
    END IF;
    SELECT * INTO prior FROM agw_directory_profiles
        WHERE (issuer,subject)=(directory.issuer,person.id);
    IF prior.external_id<>identity_data->>'externalId' OR EXISTS (
        SELECT FROM agw_directory_profiles
        WHERE issuer=directory.issuer AND external_id=identity_data->>'externalId'
          AND subject<>person.id
    ) THEN
        RAISE EXCEPTION 'External identity conflict';
    END IF;

    preview := jsonb_build_object('directory',directory.uid,'revision',directory.revision,
        'name',person.name,'suspended',person.suspended,'proposed',identity_data,
        'rebindFrom',CASE WHEN prior.directory_uid<>directory.uid THEN
            jsonb_build_object('directory',prior.directory_uid,'version',prior.version) END,
        'previous',CASE WHEN prior.directory_uid=directory.uid THEN jsonb_build_object(
            'version',prior.version,'userName',prior.username,'email',prior.email) END);
    IF confirmed IS NULL THEN RETURN preview; END IF;
    IF confirmed<>preview THEN RAISE EXCEPTION 'Stale profile preview'; END IF;
    IF prior.directory_uid<>directory.uid OR (prior.username,prior.email) IS DISTINCT FROM (identity_data->>'userName',identity_data->>'email') THEN
        INSERT INTO agw_directory_profiles
            (directory_uid,issuer,subject,external_id,username,email,directory_revision)
        VALUES (directory.uid,directory.issuer,person.id,identity_data->>'externalId',
                identity_data->>'userName',identity_data->>'email',directory.revision)
        ON CONFLICT (issuer,subject) DO UPDATE SET directory_uid=excluded.directory_uid,
            username=excluded.username, email=excluded.email, version=prior.version+1,
            directory_revision=excluded.directory_revision, confirmed_by=session_user, confirmed_at=clock_timestamp();
    END IF;
    RETURN identity_data;
END $$;
REVOKE EXECUTE ON FUNCTION agw_directory_profile(text,jsonb,jsonb) FROM PUBLIC;
