import type { ImportedMeal } from "./api";

function nutrient(value: number | null, unit: string): string {
  return value === null ? "Не указано" : value.toString().replace(".", ",") + " " + unit;
}

export function ImportedHistory({ meals }: { meals: ImportedMeal[] }) {
  if (meals.length === 0) return <p>В истории до перехода пока нет записей.</p>;

  const groups = new Map<string | null, ImportedMeal[]>();
  for (const meal of meals) {
    const group = groups.get(meal.date);
    if (group) group.push(meal);
    else groups.set(meal.date, [meal]);
  }

  const knownDates = [...groups.keys()].filter(date => date !== null).sort().reverse();
  const orderedDates = groups.has(null) ? [...knownDates, null] : knownDates;

  return (
    <>
      <p>Архив питания, доступный только для чтения.</p>
      {orderedDates.map(date => (
        <section key={date ?? "unknown"} aria-labelledby={"imported-date-" + (date ?? "unknown")}>
          <h2 id={"imported-date-" + (date ?? "unknown")}>
            {date === null ? "Дата не указана" : <time dateTime={date}>{date}</time>}
          </h2>
          <ul className="meal-list">
            {groups.get(date)!.map(meal => (
              <li key={meal.id}>
                <article>
                  <h3>{meal.name}</h3>
                  <dl>
                    <dt>Время</dt><dd>{meal.time ?? "Не указано"}</dd>
                    <dt>Порция</dt><dd>{meal.portion ?? "Не указано"}</dd>
                    <dt>Калории</dt><dd>{nutrient(meal.calories, "ккал")}</dd>
                    <dt>Белки</dt><dd>{nutrient(meal.protein_g, "г")}</dd>
                    <dt>Жиры</dt><dd>{nutrient(meal.fat_g, "г")}</dd>
                    <dt>Углеводы</dt><dd>{nutrient(meal.carbs_g, "г")}</dd>
                  </dl>
                </article>
              </li>
            ))}
          </ul>
        </section>
      ))}
    </>
  );
}
