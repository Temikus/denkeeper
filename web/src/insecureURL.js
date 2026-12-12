// isInsecureBaseURL mirrors config.InsecureBaseURL on the server: plain http
// to any host other than exactly localhost, 127.0.0.0/8 or ::1. The caller
// decides whether a key is involved. A value that does not parse is not flagged.
export function isInsecureBaseURL(raw) {
  let u
  try {
    u = new URL((raw || '').trim())
  } catch {
    return false
  }
  if (u.protocol !== 'http:' || !u.hostname) return false
  const host = u.hostname.toLowerCase()
  if (host === 'localhost' || host === '[::1]') return false
  // URL rewrites shorthand such as 127.1 to 127.0.0.1; the server does not
  // accept the shorthand as loopback, so compare with the host as written.
  const authority = raw.trim().replace(/^[a-z][a-z0-9+.-]*:\/\//i, '').split(/[/?#]/)[0]
  const written = authority.slice(authority.lastIndexOf('@') + 1).replace(/:\d*$/, '').toLowerCase()
  return !(/^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host) && written === host)
}
