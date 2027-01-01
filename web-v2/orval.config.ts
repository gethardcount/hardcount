// Orval writes the typed React Query hooks from the API description
// (api/openapi.yaml, copied by scripts/copy-openapi-spec.mjs). They go into
// src/lib/gen/: queries.gen.ts, and one file for each type in schemas/.
//
// The hooks send their requests through orvalClient.ts, which calls apiRequest
// in src/lib/api.ts. So they use the same cookies, errors and request IDs as
// the requests written by hand.
import { defineConfig } from 'orval'

export default defineConfig({
  hardcount: {
    input: {
      target: './public/openapi.yaml',
    },
    output: {
      mode: 'single',
      target: './src/lib/gen/queries.gen.ts',
      schemas: './src/lib/gen/schemas',
      client: 'react-query',
      override: {
        mutator: {
          path: './src/lib/orvalClient.ts',
          name: 'orvalClient',
        },
        // Do not set useQuery or useMutation. With both, orval writes both
        // hooks for every route. By default a GET gets a query and every other
        // method a mutation.
        query: {
          signal: false,
        },
        // Our client returns only the body and throws on an error. Without
        // this, the types would say that each answer also has a status and
        // headers.
        fetch: {
          includeHttpResponseReturnType: false,
        },
      },
      prettier: false,
      // Never set clean. It would delete all of src/lib/, with the files
      // written by hand. `npm run gen` deletes src/lib/gen/ first, so that a
      // type whose route is gone does not stay.
    },
  },
})
