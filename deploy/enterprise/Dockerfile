FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd
# Match the upstream image so default projected xDS credentials resolve from /var/run.
WORKDIR /
ARG BINARY
COPY --chmod=0555 ${BINARY} /app/agentgateway
ENV AGENTGATEWAY_ENV=container
USER 65532:65532
ENTRYPOINT ["/app/agentgateway"]
