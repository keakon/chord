import { defineCollection } from 'astro:content';
import { z } from 'astro/zod';
import { docsLoader } from '@astrojs/starlight/loaders';
import { docsSchema } from '@astrojs/starlight/schema';

// Extra hero content for the two hand-written landing pages. The Hero override
// (src/components/Hero.astro) renders it; pages without it keep Starlight's hero.
const landingSchema = z.object({ landing: z.boolean().optional() });

export const collections = {
  docs: defineCollection({
    loader: docsLoader(),
    schema: docsSchema({ extend: landingSchema }),
  }),
};
