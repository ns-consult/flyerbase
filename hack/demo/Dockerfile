# The flyer triage agents for the demo (hack/demo.sh): both agent programs,
# built on the host, and the agents' manifests and prompts. There is no
# entrypoint: each agent's Function names its program as the first arg.
FROM gcr.io/distroless/static:nonroot
COPY flyerbase-agent flyer-checker /
COPY agents /flyer-triage/agents
