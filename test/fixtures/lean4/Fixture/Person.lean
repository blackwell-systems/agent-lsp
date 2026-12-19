/-- A person with a name and an age. -/
structure Person where
  name : String
  age : Nat
deriving Repr

/-- The next birthday adds one year. -/
def Person.birthday (p : Person) : Person :=
  { p with age := p.age + 1 }

theorem Person.birthday_age (p : Person) : p.birthday.age = p.age + 1 := by
  rfl
