FROM scratch
COPY --chmod=0555 agentgateway-enterprise /enterprise
COPY --chown=10101:10101 ui/ /ui/
USER 10101:10101
ENTRYPOINT ["/enterprise"]
