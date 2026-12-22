BEGIN;
CREATE ROLE profile_operator;
GRANT EXECUTE ON FUNCTION agw_directory_profile TO profile_operator;
SET LOCAL ROLE profile_operator;
DO $$
DECLARE
    profile jsonb := '{"issuer":"https://idp.example","subject":"u","externalId":"123","userName":"alice","email":"a@example.com"}';
    preview jsonb;
    candidate jsonb;
BEGIN
    ASSERT NOT has_table_privilege('agw_directory_profiles','SELECT');
    ASSERT NOT has_table_privilege('agw_config_resources','UPDATE');
    preview := agw_directory_profile(current_schema(),profile);
    ASSERT preview->>'previous' IS NULL AND preview->>'name'='Alice';
    PERFORM agw_directory_profile(current_schema(),profile,preview);
    FOREACH candidate IN ARRAY ARRAY[
        profile-'subject',profile-'issuer',profile-'externalId',
        profile || '{"subject":"v"}',profile || '{"externalId":"replacement"}',
        profile || '{"issuer":"https://other.example"}',profile || '{"userName":null}',
        profile || '{"subject":"u "}',profile || '{"admin":true}'
    ] LOOP
        BEGIN
            PERFORM agw_directory_profile(current_schema(),candidate);
            ASSERT false, 'invalid profile accepted';
        EXCEPTION WHEN raise_exception THEN
            ASSERT SQLERRM IN ('External identity conflict','Invalid profile field',
                'Expected issuer, subject, externalId and userName',
                'No existing directory user with this issuer and subject');
        END;
    END LOOP;
    profile := profile || '{"userName":"renamed","email":"new@example.com"}';
    BEGIN
        PERFORM agw_directory_profile(current_schema(),profile,preview);
        ASSERT false, 'replayed preview';
    EXCEPTION WHEN raise_exception THEN ASSERT SQLERRM='Stale profile preview';
    END;
    preview := agw_directory_profile(current_schema(),profile);
    ASSERT preview#>>'{previous,email}'='a@example.com';
    PERFORM agw_directory_profile(current_schema(),profile,preview);
    preview := agw_directory_profile(current_schema(),profile);
    PERFORM agw_directory_profile(current_schema(),profile,preview);
    ASSERT preview#>>'{previous,version}'='2';
    -- Even a shared email and name never transfer the active user's identity.
    profile := profile || '{"subject":"v","externalId":"124"}';
    preview := agw_directory_profile(current_schema(),profile);
    ASSERT preview->>'suspended'='true';
    PERFORM agw_directory_profile(current_schema(),profile,preview);
END $$;
RESET ROLE;
DO $$
BEGIN
    ASSERT (SELECT count(*)=2 FROM agw_directory_profiles WHERE username='renamed' AND email='new@example.com');
    ASSERT (SELECT count(*)=2 FROM agw_directory_bindings WHERE subject='u');
    ASSERT (SELECT suspended FROM agw_directory_users WHERE id='v');
    ASSERT (SELECT count(*)=1 FROM agw_directory_history);
END $$;
ROLLBACK;
