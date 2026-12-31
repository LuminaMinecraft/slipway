# Two ways to use containers. Pick one.
#
# A) Self-updating container (plain Docker): slipway is the entrypoint and updates live.
#    Mount a volume at /var/lib/app and run with --init.
FROM node:22-slim AS self-updating
COPY slipway /usr/local/bin/slipway
COPY web.json /etc/slipway.agent.json
ENTRYPOINT ["slipway", "run", "-config", "/etc/slipway.agent.json"]

# B) Fixed image (Kubernetes and friends): verified files are baked in, and the platform does
#    the rolling update. Build with: --target fixed --secret id=token,src=token.txt
FROM node:22-slim AS fetch
COPY slipway /usr/local/bin/slipway
COPY web.json /tmp/agent.json
RUN --mount=type=secret,id=token SLIPWAY_TOKEN_FILE=/run/secrets/token slipway fetch -config /tmp/agent.json -to /app

FROM node:22-slim AS fixed
COPY --from=fetch /app /app
WORKDIR /app
CMD ["node", "index.js"]
