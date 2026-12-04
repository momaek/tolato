export const DEFAULT_DOWNLOAD_PROXY = 'https://gh-proxy.org'

const INSTALL_SCRIPT = 'https://raw.githubusercontent.com/momaek/tolato/main/scripts/install.sh'
const GITHUB_RELEASES = 'https://github.com/momaek/tolato/releases'

// The result is pasted into a root shell, so only accept characters that need
// no quoting there.
const SAFE_PROXY_URL = /^https?:\/\/[A-Za-z0-9][A-Za-z0-9.-]*(:\d+)?(\/[A-Za-z0-9._~/-]*)?$/

// Blank means the default proxy and a missing scheme means https. Returns null
// when the input isn't a usable URL.
export function normalizeDownloadProxy(input: string): string | null {
  let url = input.trim()
  if (!url) return DEFAULT_DOWNLOAD_PROXY
  if (!url.includes('://')) url = `https://${url}`
  return SAFE_PROXY_URL.test(url) ? url.replace(/\/+$/, '') : null
}

// Fetches both install.sh and the agent binary from GitHub through `proxy`, so
// the node needs this server only for the agent connection itself. The variable
// goes after `sudo`, which would otherwise drop it from the environment. No
// version is pinned: install.sh defaults to the latest agent release.
export function withDownloadProxy(installCmd: string, proxy: string): string {
  return installCmd.replace(
    /^curl -fsSL \S+ \| sudo bash /,
    () =>
      `curl -fsSL ${proxy}/${INSTALL_SCRIPT} | sudo TOLATO_DOWNLOAD_BASE=${proxy}/${GITHUB_RELEASES} bash `,
  )
}
