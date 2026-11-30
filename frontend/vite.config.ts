import {defineConfig, Plugin} from 'vite'
import react from '@vitejs/plugin-react'
import {mkdirSync, writeFileSync} from 'node:fs'
import {resolve} from 'node:path'

// main.go embeds this directory (//go:embed all:frontend/dist), so it must
// exist before any Go code compiles — a tracked dist/.gitkeep is what makes
// `go test ./...` work on a fresh clone. Vite empties outDir on every build,
// which would delete that placeholder and leave the tree dirty (release.sh
// refuses to run on a dirty tree). Put it back once the bundle is written.
function keepDistPlaceholder(): Plugin {
  let placeholderDir = ''
  return {
    name: 'keep-dist-placeholder',
    apply: 'build',
    configResolved(config) {
      placeholderDir = resolve(config.root, config.build.outDir)
    },
    closeBundle() {
      mkdirSync(placeholderDir, {recursive: true})
      writeFileSync(resolve(placeholderDir, '.gitkeep'), '')
    },
  }
}

// The Go asset handler owns these two prefixes: main.go serves generated
// artifacts from /atelier-artifact/ and staged-upload slices POST to
// /atelier-media-upload/. Under `wails dev` every request is proxied to vite
// first and handed to Go only when vite answers 404 — so they must 404 here,
// not fall through to vite's index.html fallback, which answers 200 for any
// unknown path (vite 3 answered 404). Without this, dev mode would serve
// index.html for artifacts and upload slices would "succeed" without reaching
// Go. Production is unaffected: the webview talks to the asset handler
// directly.
function backendOwnedRoutes(): Plugin {
  return {
    name: 'atelier-backend-routes',
    apply: 'serve',
    configureServer(server) {
      server.middlewares.use((request, response, next) => {
        const url = request.url ?? ''
        if (url.startsWith('/atelier-artifact/') || url.startsWith('/atelier-media-upload/')) {
          response.statusCode = 404
          response.end()
          return
        }
        next()
      })
    },
  }
}

// https://vitejs.dev/config/
export default defineConfig({
  plugins: [react(), keepDistPlaceholder(), backendOwnedRoutes()]
})
