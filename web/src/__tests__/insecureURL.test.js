import { describe, test, expect } from 'vitest'
import { isInsecureBaseURL } from '../insecureURL.js'

describe('isInsecureBaseURL', () => {
  test('plain http to a non-loopback host is insecure', () => {
    for (const u of [
      'http://192.168.1.10:8000/v1',
      'http://localhost.example.com', // starts with localhost, is not loopback
      'http://127.1:8000', // the server does not treat shorthand as loopback
      'http://127.1/127.0.0.1', // the written-out form in the path does not count
    ]) {
      expect(isInsecureBaseURL(u), u).toBe(true)
    }
  })

  test('https, loopback, and unparseable values are not flagged', () => {
    for (const u of [
      'https://192.168.1.10:8000/v1',
      'http://LOCALHOST:4000',
      'http://127.5.5.5:8000', // all of 127.0.0.0/8, not only .1
      'http://[::1]:8000/v1',
      'localhost:8000',
      '',
    ]) {
      expect(isInsecureBaseURL(u), u).toBe(false)
    }
  })
})
