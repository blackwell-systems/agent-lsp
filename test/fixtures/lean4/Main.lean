import Fixture

def main : IO Unit := do
  let ada : Person := { name := "Ada", age := 36 }
  IO.println (greet ada)
  IO.println (greet ada.birthday)
