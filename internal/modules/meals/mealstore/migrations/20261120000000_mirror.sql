-- +goose Up

-- norish mirror (derived; safe to rebuild) and the ingredient label cache.
CREATE TABLE mirror_recipes (
  norish_id TEXT PRIMARY KEY,
  version INTEGER NOT NULL,
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '',
  servings INTEGER NOT NULL DEFAULT 0,
  prep_minutes INTEGER,
  cook_minutes INTEGER,
  total_minutes INTEGER,
  categories_json TEXT NOT NULL DEFAULT '[]',  -- norish categories (Breakfast/Lunch/Dinner/Snack)
  tags_json TEXT NOT NULL DEFAULT '[]',
  cuisines_json TEXT NOT NULL DEFAULT '[]',
  avg_rating REAL,
  rating_count INTEGER NOT NULL DEFAULT 0,
  image TEXT NOT NULL DEFAULT '',
  steps_text TEXT NOT NULL DEFAULT '',
  meal_types_json TEXT,                        -- classified meal types when categories are empty
  meal_types_source TEXT,                      -- norish | classified
  status TEXT NOT NULL DEFAULT 'active',       -- active | gone
  norish_created_at TEXT NOT NULL DEFAULT '',
  norish_updated_at TEXT NOT NULL DEFAULT '',
  synced_at TEXT NOT NULL
);

CREATE TABLE mirror_recipe_ingredients (
  norish_recipe_id TEXT NOT NULL REFERENCES mirror_recipes(norish_id) ON DELETE CASCADE,
  ord INTEGER NOT NULL,
  ingredient_key TEXT NOT NULL,                -- norish ingredientId, else "name:<normalized>"
  norish_ingredient_id TEXT,
  name TEXT NOT NULL,
  amount REAL,
  unit TEXT,
  PRIMARY KEY (norish_recipe_id, ord)
);
CREATE INDEX idx_mirror_ingredients_key ON mirror_recipe_ingredients(ingredient_key);

CREATE VIRTUAL TABLE mirror_fts USING fts5(
  norish_id UNINDEXED, name, tags, cuisines, ingredients,
  tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TABLE ingredient_labels (
  ingredient_key TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  diet_label TEXT,                             -- vegan | vegetarian | pescetarian | meat; NULL = unknown
  allergens_json TEXT NOT NULL DEFAULT '[]',
  age_safety_json TEXT NOT NULL DEFAULT '[]',
  confidence REAL NOT NULL DEFAULT 0,
  source TEXT NOT NULL,                        -- model | human
  model TEXT NOT NULL DEFAULT '',
  prompt_version TEXT NOT NULL DEFAULT '',
  classified_at TEXT NOT NULL
);

-- +goose Down
DROP TABLE ingredient_labels;
DROP TABLE mirror_fts;
DROP TABLE mirror_recipe_ingredients;
DROP TABLE mirror_recipes;
