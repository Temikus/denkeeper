import { describe, test, expect, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { http, HttpResponse } from 'msw'
import { server } from '../../test/server.js'
import { token, authMode } from '../../store.js'
import Providers from '../../pages/Providers.svelte'

beforeEach(() => {
  token.set('test-key')
  authMode.set('token')
})

describe('Providers page', () => {
  test('renders page title', async () => {
    render(Providers)
    expect(screen.getByText('Providers')).toBeInTheDocument()
  })

  test('renders LLM Defaults section with data', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('LLM Defaults')).toBeInTheDocument()
      expect(screen.getByText('openrouter')).toBeInTheDocument()
      expect(screen.getByText('anthropic/claude-3-opus')).toBeInTheDocument()
    })
  })

  test('renders all four provider cards', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('Anthropic')).toBeInTheDocument()
      expect(screen.getByText('OpenRouter')).toBeInTheDocument()
      expect(screen.getByText('OpenAI')).toBeInTheDocument()
      expect(screen.getByText('Ollama')).toBeInTheDocument()
    })
  })

  test('shows enabled/not-configured status per provider', async () => {
    render(Providers)
    await waitFor(() => {
      const statuses = document.querySelectorAll('.provider-status')
      expect(statuses).toHaveLength(4)
      // anthropic and openai are not configured; openrouter and ollama are enabled
      const texts = [...statuses].map(s => s.textContent.trim())
      expect(texts).toEqual(['Not configured', 'Enabled', 'Not configured', 'Enabled'])
    })
  })

  test('shows API key status and base URL fields', async () => {
    render(Providers)
    await waitFor(() => {
      // Anthropic, OpenRouter, OpenAI show API key status (not Ollama)
      const keyLabels = screen.getAllByText('API Key')
      expect(keyLabels).toHaveLength(3)

      // Ollama shows its base URL
      expect(screen.getByText('http://localhost:11434')).toBeInTheDocument()
    })
  })

  test('shows loading state initially', () => {
    render(Providers)
    expect(screen.getByText('Loading...')).toBeInTheDocument()
  })

  test('error state shows ErrorBanner', async () => {
    server.use(
      http.get('/api/v1/llm/providers', () =>
        HttpResponse.json({ error: 'Provider fetch failed' }, { status: 500 })
      )
    )

    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('Provider fetch failed')).toBeInTheDocument()
    })
  })

  test('edit config button shows form with current values', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('LLM Defaults')).toBeInTheDocument()
    })

    // Click Edit on the config card
    const editButtons = screen.getAllByText('Edit')
    await fireEvent.click(editButtons[0])

    await waitFor(() => {
      expect(screen.getByLabelText('Default Provider')).toBeInTheDocument()
    })
  })

  test('save config triggers PATCH and shows success', async () => {
    server.use(
      http.patch('/api/v1/llm/config', () => HttpResponse.json({ ok: true }))
    )

    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('LLM Defaults')).toBeInTheDocument()
    })

    const editButtons = screen.getAllByText('Edit')
    await fireEvent.click(editButtons[0])

    await waitFor(() => {
      expect(screen.getByText('Save')).toBeInTheDocument()
    })

    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => {
      expect(screen.getByText('Saved')).toBeInTheDocument()
    })
  })

  test('cancel config edit returns to display mode', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('LLM Defaults')).toBeInTheDocument()
    })

    const editButtons = screen.getAllByText('Edit')
    await fireEvent.click(editButtons[0])

    await waitFor(() => {
      expect(screen.getByText('Cancel')).toBeInTheDocument()
    })

    await fireEvent.click(screen.getByText('Cancel'))

    await waitFor(() => {
      // Should be back in display mode with Edit button
      const edits = screen.getAllByText('Edit')
      expect(edits.length).toBeGreaterThan(0)
    })
  })

  test('edit provider shows form fields', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('Anthropic')).toBeInTheDocument()
    })

    // Click Edit on Anthropic card (second Edit button — first is config)
    const editButtons = screen.getAllByText('Edit')
    await fireEvent.click(editButtons[1])

    await waitFor(() => {
      expect(screen.getByLabelText('API Key')).toBeInTheDocument()
      expect(screen.getByLabelText('Base URL')).toBeInTheDocument()
    })
  })

  // Opens the second provider's edit form (openrouter) and returns after Save shows.
  async function editSecondProvider() {
    render(Providers)
    await waitFor(() => expect(screen.getByText('Anthropic')).toBeInTheDocument())
    await fireEvent.click(screen.getAllByText('Edit')[1])
    await waitFor(() => expect(screen.getByText('Save')).toBeInTheDocument())
  }

  test('a live save says Saved with no restart hint', async () => {
    server.use(http.patch('/api/v1/llm/providers/:name', () => HttpResponse.json({ status: 'updated', restart_required: false })))
    await editSecondProvider()

    await fireEvent.input(screen.getByLabelText('API Key'), { target: { value: 'sk-test-123' } })
    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => expect(screen.getByText('Saved')).toBeInTheDocument())
  })

  test('a save the server could not apply live asks for a restart', async () => {
    server.use(http.patch('/api/v1/llm/providers/:name', () => HttpResponse.json({ status: 'updated', restart_required: true })))
    await editSecondProvider()

    await fireEvent.input(screen.getByLabelText('API Key'), { target: { value: 'sk-test-123' } })
    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => expect(screen.getByText('Saved. Restart to apply.')).toBeInTheDocument())
  })

  test('a changed price override asks for a restart', async () => {
    server.use(http.patch('/api/v1/llm/providers/:name', () => HttpResponse.json({ status: 'updated', restart_required: false })))
    await editSecondProvider()

    await fireEvent.input(screen.getByLabelText('Fallback Rate ($/1K tokens)'), { target: { value: '0.002' } })
    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => expect(screen.getByText('Saved. Restart to apply price overrides.')).toBeInTheDocument())
  })

  test('an added model price override asks for a restart', async () => {
    server.use(http.patch('/api/v1/llm/providers/:name', () => HttpResponse.json({ status: 'updated', restart_required: false })))
    await editSecondProvider()

    await fireEvent.click(screen.getByText('Add Override'))
    await fireEvent.input(screen.getByPlaceholderText('model-name'), { target: { value: 'anthropic/claude-sonnet-5-5' } })
    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => expect(screen.getByText('Saved. Restart to apply price overrides.')).toBeInTheDocument())
  })

  test('creating a provider without a live runtime says to restart', async () => {
    server.use(http.post('/api/v1/llm/providers', () => HttpResponse.json({ name: 'my-openai', status: 'created', restart_required: true }, { status: 201 })))
    render(Providers)
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'my-openai' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await waitFor(() => expect(screen.getByTestId('provider-create-notice')).toHaveTextContent('my-openai is saved. Restart denkeeper to use it.'))
  })

  test('a failed refresh after create keeps the restart notice', async () => {
    let created = false
    server.use(
      http.post('/api/v1/llm/providers', () => { created = true; return HttpResponse.json({ name: 'my-openai', status: 'created', restart_required: true }, { status: 201 }) }),
      http.get('/api/v1/llm/providers', () => (created ? HttpResponse.json({ error: 'boom' }, { status: 500 }) : undefined)),
    )
    render(Providers)
    await fireEvent.click(await screen.findByTestId('add-provider-btn'))
    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'my-openai' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await screen.findByText('boom')
    expect(screen.getByTestId('provider-create-notice')).toHaveTextContent('my-openai is saved. Restart denkeeper to use it.')
  })

  test('deleting the provider a restart notice names clears the notice', async () => {
    server.use(http.post('/api/v1/llm/providers', () => HttpResponse.json({ name: 'openai', status: 'created', restart_required: true }, { status: 201 })))
    render(Providers)
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'openai' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))
    await waitFor(() => expect(screen.getByTestId('provider-create-notice')).toBeInTheDocument())

    await fireEvent.click((await screen.findAllByTestId('delete-provider-btn'))[2])
    await fireEvent.click(screen.getByTestId('delete-confirm-btn'))

    await waitFor(() => expect(screen.queryByTestId('provider-create-notice')).not.toBeInTheDocument())
  })

  test('creating a provider that applies live shows no restart notice', async () => {
    server.use(http.post('/api/v1/llm/providers', () => HttpResponse.json({ name: 'my-openai', status: 'created', restart_required: false }, { status: 201 })))
    render(Providers)
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'my-openai' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await waitFor(() => expect(screen.queryByTestId('provider-form')).not.toBeInTheDocument())
    expect(screen.queryByTestId('provider-create-notice')).not.toBeInTheDocument()
  })

  test('renders Add Provider button', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByTestId('add-provider-btn')).toBeInTheDocument()
    })
  })

  test('clicking Add Provider shows inline form', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByTestId('add-provider-btn')).toBeInTheDocument()
    })
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await waitFor(() => {
      expect(screen.getByTestId('provider-form')).toBeInTheDocument()
      expect(screen.getByTestId('provider-name-input')).toBeInTheDocument()
      expect(screen.getByTestId('provider-type-select')).toBeInTheDocument()
    })
  })

  test('create provider submits POST and closes form', async () => {
    let postCalled = false
    server.use(
      http.post('/api/v1/llm/providers', () => {
        postCalled = true
        return HttpResponse.json({ name: 'my-openai', status: 'created' }, { status: 201 })
      })
    )
    render(Providers)
    await waitFor(() => expect(screen.getByTestId('add-provider-btn')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await waitFor(() => expect(screen.getByTestId('provider-name-input')).toBeInTheDocument())

    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'my-openai' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await waitFor(() => {
      expect(postCalled).toBe(true)
      expect(screen.queryByTestId('provider-form')).not.toBeInTheDocument()
    })
  })

  test('create form offers the plain-http opt-out only for a keyed LAN http URL', async () => {
    let postBody = null
    server.use(
      http.post('/api/v1/llm/providers', async ({ request }) => {
        postBody = await request.json()
        return HttpResponse.json({ name: 'lan', status: 'created' }, { status: 201 })
      })
    )
    const { container } = render(Providers)
    await waitFor(() => expect(screen.getByTestId('add-provider-btn')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await waitFor(() => expect(screen.getByTestId('provider-name-input')).toBeInTheDocument())

    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'lan' } })
    await fireEvent.input(container.querySelector('#new-provider-baseurl'), { target: { value: 'http://192.168.1.10:8000/v1' } })
    expect(screen.queryByTestId('new-provider-insecure')).not.toBeInTheDocument() // no key yet
    await fireEvent.input(container.querySelector('#new-provider-apikey'), { target: { value: 'sk-x' } })
    await fireEvent.input(container.querySelector('#new-provider-baseurl'), { target: { value: 'https://192.168.1.10:8000/v1' } })
    expect(screen.queryByTestId('new-provider-insecure')).not.toBeInTheDocument()

    await fireEvent.input(container.querySelector('#new-provider-baseurl'), { target: { value: 'http://192.168.1.10:8000/v1' } })
    const box = await screen.findByTestId('new-provider-insecure')
    await fireEvent.click(box)
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await waitFor(() => expect(postBody).toMatchObject({ name: 'lan', base_url: 'http://192.168.1.10:8000/v1', allow_insecure_base_url: true }))
  })

  test('create form sends no opt-out once the URL is back on https', async () => {
    let postBody = null
    server.use(
      http.post('/api/v1/llm/providers', async ({ request }) => {
        postBody = await request.json()
        return HttpResponse.json({ name: 'lan', status: 'created' }, { status: 201 })
      })
    )
    const { container } = render(Providers)
    await waitFor(() => expect(screen.getByTestId('add-provider-btn')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await waitFor(() => expect(screen.getByTestId('provider-name-input')).toBeInTheDocument())

    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'lan' } })
    await fireEvent.input(container.querySelector('#new-provider-apikey'), { target: { value: 'sk-x' } })
    await fireEvent.input(container.querySelector('#new-provider-baseurl'), { target: { value: 'http://192.168.1.10:8000/v1' } })
    await fireEvent.click(await screen.findByTestId('new-provider-insecure'))
    await fireEvent.input(container.querySelector('#new-provider-baseurl'), { target: { value: 'https://gw.example.com/v1' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await waitFor(() => expect(postBody).not.toBeNull())
    expect(postBody.allow_insecure_base_url).toBeUndefined()
  })

  test('editing a keyed http provider patches the plain-http opt-out', async () => {
    let patchBody = null
    server.use(
      http.get('/api/v1/llm/providers', () => HttpResponse.json({
        default_provider: 'lan', default_model: '', providers: [
          { name: 'lan', type: 'openai', enabled: true, api_key_set: true, base_url: 'http://192.168.1.10:8000/v1' },
        ], deciders: [],
      })),
      http.patch('/api/v1/llm/providers/:name', async ({ request }) => {
        patchBody = await request.json()
        return HttpResponse.json({ status: 'updated' })
      }),
    )
    render(Providers)
    await waitFor(() => expect(screen.getByText('http://192.168.1.10:8000/v1')).toBeInTheDocument())
    expect(screen.queryByText(/key sent unencrypted/)).not.toBeInTheDocument()

    await fireEvent.click(screen.getAllByText('Edit')[1])
    await fireEvent.click(await screen.findByTestId('edit-provider-insecure-lan'))
    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => expect(patchBody).toEqual({ allow_insecure_base_url: true }))
    expect(await screen.findByText(/key sent unencrypted/)).toBeInTheDocument()
  })

  test('edit form pre-fills an enabled opt-out and does not re-send it unchanged', async () => {
    let patchBody = null
    server.use(
      http.get('/api/v1/llm/providers', () => HttpResponse.json({
        default_provider: 'lan', default_model: '', providers: [
          { name: 'lan', type: 'openai', enabled: true, api_key_set: true, base_url: 'http://192.168.1.10:8000/v1', allow_insecure_base_url: true },
        ], deciders: [],
      })),
      http.patch('/api/v1/llm/providers/:name', async ({ request }) => {
        patchBody = await request.json()
        return HttpResponse.json({ status: 'updated' })
      }),
    )
    render(Providers)
    await waitFor(() => expect(screen.getByText(/key sent unencrypted/)).toBeInTheDocument())
    await fireEvent.click(screen.getAllByText('Edit')[1])
    expect(await screen.findByTestId('edit-provider-insecure-lan')).toBeChecked()
    await fireEvent.input(screen.getByLabelText('Organization'), { target: { value: 'org-1' } })
    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => expect(patchBody).toEqual({ organization: 'org-1' }))
  })

  test('edit form hides the opt-out for an https provider', async () => {
    server.use(
      http.get('/api/v1/llm/providers', () => HttpResponse.json({
        default_provider: 'gw', default_model: '', providers: [
          { name: 'gw', type: 'openai', enabled: true, api_key_set: true, base_url: 'https://gw.example.com/v1' },
        ], deciders: [],
      })),
    )
    render(Providers)
    await waitFor(() => expect(screen.getByText('https://gw.example.com/v1')).toBeInTheDocument())
    await fireEvent.click(screen.getAllByText('Edit')[1])
    await waitFor(() => expect(screen.getByText('Save')).toBeInTheDocument())
    expect(screen.queryByTestId('edit-provider-insecure-gw')).not.toBeInTheDocument()
  })

  test('create provider shows error for invalid name', async () => {
    render(Providers)
    await waitFor(() => expect(screen.getByTestId('add-provider-btn')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('add-provider-btn'))
    await waitFor(() => expect(screen.getByTestId('provider-name-input')).toBeInTheDocument())

    await fireEvent.input(screen.getByTestId('provider-name-input'), { target: { value: 'INVALID' } })
    await fireEvent.click(screen.getByTestId('provider-save-btn'))

    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent('lowercase alphanumeric')
    })
  })

  test('delete button shows confirmation panel', async () => {
    render(Providers)
    await waitFor(() => expect(screen.getByText('Anthropic')).toBeInTheDocument())

    const deleteButtons = screen.getAllByTestId('delete-provider-btn')
    await fireEvent.click(deleteButtons[0])

    await waitFor(() => {
      expect(screen.getByTestId('delete-confirm')).toBeInTheDocument()
    })
  })

  test('provider card shows cost fields in display mode', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('Anthropic')).toBeInTheDocument()
      // Anthropic has cost_limit_soft: 5.0 and cost_limit_hard: 10.0
      expect(screen.getByText('$5.00')).toBeInTheDocument()
      expect(screen.getByText('$10.00')).toBeInTheDocument()
    })
  })

  test('edit provider shows cost inputs', async () => {
    render(Providers)
    await waitFor(() => {
      expect(screen.getByText('Anthropic')).toBeInTheDocument()
    })

    const editButtons = screen.getAllByText('Edit')
    await fireEvent.click(editButtons[1])

    await waitFor(() => {
      expect(screen.getByLabelText('Soft Limit ($)')).toBeInTheDocument()
      expect(screen.getByLabelText('Hard Limit ($)')).toBeInTheDocument()
      expect(screen.getByLabelText('Fallback Rate ($/1K tokens)')).toBeInTheDocument()
      expect(screen.getByText('Model Price Overrides')).toBeInTheDocument()
    })
  })

  test('save provider sends cost fields in PATCH', async () => {
    let patchBody = null
    server.use(
      http.patch('/api/v1/llm/providers/:name', async ({ request }) => {
        patchBody = await request.json()
        return HttpResponse.json({ status: 'updated' })
      })
    )

    render(Providers)
    await waitFor(() => expect(screen.getByText('Anthropic')).toBeInTheDocument())

    const editButtons = screen.getAllByText('Edit')
    await fireEvent.click(editButtons[1])

    await waitFor(() => expect(screen.getByLabelText('Soft Limit ($)')).toBeInTheDocument())

    const softInput = screen.getByLabelText('Soft Limit ($)')
    await fireEvent.input(softInput, { target: { value: '3' } })

    await fireEvent.click(screen.getByText('Save'))

    await waitFor(() => {
      expect(patchBody).not.toBeNull()
      expect(patchBody.cost_limit_soft).toBe(3)
    })
  })

  test('confirm delete calls DELETE and refreshes list', async () => {
    let deleteCalled = false
    server.use(
      http.delete('/api/v1/llm/providers/:name', () => {
        deleteCalled = true
        return new HttpResponse(null, { status: 204 })
      })
    )
    render(Providers)
    await waitFor(() => expect(screen.getByText('Anthropic')).toBeInTheDocument())

    const deleteButtons = screen.getAllByTestId('delete-provider-btn')
    await fireEvent.click(deleteButtons[0])

    await waitFor(() => expect(screen.getByTestId('delete-confirm-btn')).toBeInTheDocument())
    await fireEvent.click(screen.getByTestId('delete-confirm-btn'))

    await waitFor(() => {
      expect(deleteCalled).toBe(true)
    })
  })

  test('renders the Decision Models section', async () => {
    render(Providers)
    await waitFor(() => expect(screen.getByTestId('decision-models')).toBeInTheDocument())
    expect(screen.getByTestId('add-decider-btn')).toBeInTheDocument()
  })

  test('add=openrouter deep link opens the provider form set to OpenRouter', async () => {
    window.location.hash = '#/providers?add=openrouter'
    window.dispatchEvent(new HashChangeEvent('hashchange'))
    try {
      render(Providers)
      await waitFor(() => expect(screen.getByTestId('provider-type-select')).toHaveValue('openrouter'))
    } finally {
      window.location.hash = ''
      window.dispatchEvent(new HashChangeEvent('hashchange'))
    }
  })
})
