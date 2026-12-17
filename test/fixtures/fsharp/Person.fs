module Person

type Person = { Name: string; Age: int }

let greet (p: Person) = sprintf "Hello, %s" p.Name

let birthday (p: Person) = { p with Age = p.Age + 1 }
