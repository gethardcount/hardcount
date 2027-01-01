/// <reference types="vitest/config" />
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import path from 'path'
import http from 'node:http'

// Keep the connections to the API open. Without this, every request gets a new
// one, and the browser cannot reuse its own either.
const backendKeepAlive = new http.Agent({ keepAlive: true, maxSockets: 64 })

// Never close an idle connection. Node closes one after 5 seconds, but the
// browser keeps it for minutes. Its next request then goes into a closed
// connection and hangs until the browser gives up.
//
// 0 turns that off, here and for the headers. For a server that only this
// computer uses, that is safe.
function keepConnectionsAlive() {
  return {
    name: 'hardcount-dev-keepalive',
    configureServer(server: { httpServer: http.Server | null }) {
      if (server.httpServer) {
        server.httpServer.keepAliveTimeout = 0
        server.httpServer.headersTimeout = 0
      }
    },
  }
}

export default defineConfig({
  plugins: [react(), tailwindcss(), keepConnectionsAlive()],
  resolve: {
    alias: { '@': path.resolve(__dirname, './src') },
  },
  // npm test runs only the unit tests in tests/. Playwright runs the others.
  test: {
    include: ['tests/**/*.test.ts'],
  },
  server: {
    // Only this computer can open the dev server, because it can read the
    // source and run code. The default, localhost, is IPv6 only on macOS, so
    // http://127.0.0.1 would not open. For another device on a network that you
    // trust, run `npm run dev -- --host`.
    host: '127.0.0.1',
    port: Number(process.env.HARDCOUNT_DEV_PORT ?? 5173),
    proxy: {
      // Answer 502 if the API does not answer. Otherwise the browser would wait
      // for ever. The limit is longer than the 30s that the API allows a
      // request, so a slow one still gets the API's own answer.
      '/v1': {
        target: process.env.HARDCOUNT_API_TARGET ?? 'http://localhost:8080',
        changeOrigin: true,
        agent: backendKeepAlive,
        timeout: 35_000,
        proxyTimeout: 35_000,
        configure: (proxy) => {
          proxy.on('error', (err, _req, res) => {
            // This is a ServerResponse, except for a WebSocket.
            const sr = res as unknown as {
              writeHead?: (s: number, h: Record<string, string>) => void
              end?: (b?: string) => void
              headersSent?: boolean
            }
            if (sr && typeof sr.writeHead === 'function' && !sr.headersSent) {
              sr.writeHead(502, { 'Content-Type': 'application/json' })
              sr.end?.(JSON.stringify({ error: { message: `dev proxy: upstream error or timeout (${(err as NodeJS.ErrnoException).code ?? err.message})` } }))
            }
          })
        },
      },
    },
  },
})
