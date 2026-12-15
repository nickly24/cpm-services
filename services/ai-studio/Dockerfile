FROM node:24-bookworm-slim
WORKDIR /app
ENV NODE_ENV=production
COPY agent.mjs server.mjs storage.mjs test-results.mjs tools.mjs ./
USER 10001:10001
EXPOSE 8015
CMD ["node", "--max-old-space-size=192", "server.mjs"]
