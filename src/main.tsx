import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { RouterProvider } from 'react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { router } from './app/router'
import { loadPublicConfig } from './stores/publicConfig'
import './styles/tokens.css'
import './styles/fonts.css'

// Tenant subdomain routing (batch 7): fetch the public deployment config once at
// startup, before login. It never blocks rendering and failure degrades to "no
// prefill", so unconfigured deployments behave exactly as before.
void loadPublicConfig()

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 15_000,
      retry: 1,
      refetchOnWindowFocus: false,
    },
  },
})

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
)
