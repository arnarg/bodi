-- FTS over mirror_fts is hand-written in store/mirror.go: sqlc cannot model
-- fts5 virtual tables.

-- mirror ------------------------------------------------

-- name: ListMirrorVersions :many
SELECT norish_id, version, status FROM mirror_recipes;

-- name: UpsertMirrorRecipe :exec
INSERT INTO mirror_recipes (norish_id, version, name, description, url, servings, prep_minutes,
  cook_minutes, total_minutes, categories_json, tags_json, cuisines_json, avg_rating, rating_count,
  image, steps_text, meal_types_json, meal_types_source, status, norish_created_at,
  norish_updated_at, synced_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)
ON CONFLICT (norish_id) DO UPDATE SET
  version = excluded.version, name = excluded.name, description = excluded.description,
  url = excluded.url, servings = excluded.servings, prep_minutes = excluded.prep_minutes,
  cook_minutes = excluded.cook_minutes, total_minutes = excluded.total_minutes,
  categories_json = excluded.categories_json, tags_json = excluded.tags_json,
  cuisines_json = excluded.cuisines_json, avg_rating = excluded.avg_rating,
  rating_count = excluded.rating_count, image = excluded.image, steps_text = excluded.steps_text,
  meal_types_json = CASE WHEN excluded.meal_types_source = 'norish' THEN excluded.meal_types_json
                         WHEN mirror_recipes.meal_types_source = 'classified' THEN mirror_recipes.meal_types_json
                         ELSE NULL END,
  meal_types_source = CASE WHEN excluded.meal_types_source = 'norish' THEN 'norish'
                           WHEN mirror_recipes.meal_types_source = 'classified' THEN 'classified'
                           ELSE NULL END,
  status = 'active', norish_created_at = excluded.norish_created_at,
  norish_updated_at = excluded.norish_updated_at, synced_at = excluded.synced_at;

-- Rating and image change without bumping the recipe version; refresh them from the listing.
-- name: UpdateMirrorListingFields :exec
UPDATE mirror_recipes SET avg_rating = ?, rating_count = ?, image = ?, status = 'active'
WHERE norish_id = ?;

-- name: MarkMirrorRecipeGone :exec
UPDATE mirror_recipes SET status = 'gone', synced_at = ? WHERE norish_id = ?;

-- name: DeleteMirrorIngredients :exec
DELETE FROM mirror_recipe_ingredients WHERE norish_recipe_id = ?;

-- name: InsertMirrorIngredient :exec
INSERT INTO mirror_recipe_ingredients (norish_recipe_id, ord, ingredient_key, norish_ingredient_id,
  name, amount, unit)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: GetMirrorRecipe :one
SELECT * FROM mirror_recipes WHERE norish_id = ?;

-- name: ListMirrorIngredients :many
SELECT * FROM mirror_recipe_ingredients WHERE norish_recipe_id = ? ORDER BY ord;

-- name: ListRecipesNeedingMealTypes :many
SELECT norish_id, name, description FROM mirror_recipes
WHERE status = 'active' AND meal_types_source IS NULL
ORDER BY norish_id
LIMIT ?;

-- name: SetClassifiedMealTypes :exec
UPDATE mirror_recipes SET meal_types_json = ?, meal_types_source = 'classified'
WHERE norish_id = ? AND (meal_types_source IS NULL OR meal_types_source = 'classified');

-- Distinct ingredient keys used by active recipes that have no label row yet,
-- with one example recipe name for classification context.
-- name: ListUnlabeledIngredients :many
SELECT i.ingredient_key, CAST(MIN(i.name) AS TEXT) AS name, CAST(MIN(r.name) AS TEXT) AS example_recipe
FROM mirror_recipe_ingredients i
JOIN mirror_recipes r ON r.norish_id = i.norish_recipe_id
LEFT JOIN ingredient_labels l ON l.ingredient_key = i.ingredient_key
WHERE r.status = 'active' AND l.ingredient_key IS NULL
GROUP BY i.ingredient_key
ORDER BY i.ingredient_key
LIMIT ?;

-- Human-confirmed labels are never overwritten by a model sweep.
-- name: UpsertModelIngredientLabel :exec
INSERT INTO ingredient_labels (ingredient_key, name, diet_label, allergens_json, age_safety_json,
  confidence, source, model, prompt_version, classified_at)
VALUES (?, ?, ?, ?, ?, ?, 'model', ?, ?, ?)
ON CONFLICT (ingredient_key) DO UPDATE SET
  name = excluded.name, diet_label = excluded.diet_label, allergens_json = excluded.allergens_json,
  age_safety_json = excluded.age_safety_json, confidence = excluded.confidence,
  model = excluded.model, prompt_version = excluded.prompt_version,
  classified_at = excluded.classified_at
WHERE ingredient_labels.source = 'model';

-- name: GetIngredientLabel :one
SELECT * FROM ingredient_labels WHERE ingredient_key = ?;

-- name: MirrorStats :one
SELECT
  (SELECT COUNT(*) FROM mirror_recipes WHERE status = 'active') AS active_recipes,
  (SELECT COUNT(*) FROM mirror_recipes WHERE status = 'gone') AS gone_recipes,
  (SELECT COUNT(DISTINCT i.ingredient_key) FROM mirror_recipe_ingredients i
     JOIN mirror_recipes r ON r.norish_id = i.norish_recipe_id WHERE r.status = 'active') AS ingredients,
  (SELECT COUNT(*) FROM ingredient_labels) AS labeled_ingredients,
  (SELECT COUNT(*) FROM ingredient_labels l WHERE l.diet_label IS NULL OR l.confidence < sqlc.arg(threshold)) AS uncertain_ingredients,
  (SELECT COUNT(*) FROM mirror_recipes WHERE status = 'active' AND meal_types_source IS NULL) AS recipes_missing_meal_types;

